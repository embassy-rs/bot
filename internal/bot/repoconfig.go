package bot

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"text/template"

	"embassy.dev/bot/internal/models"
	"embassy.dev/bot/toolkit/log"
	"github.com/sqlbunny/errors"
	"go.yaml.in/yaml/v3"
)

// configPath is where a repo keeps its bot config. The same path in the org's
// `.github` repo holds org-wide defaults, the way GitHub's own community
// health files work.
const configPath = ".github/embassy-bot.yaml"

const orgConfigRepo = ".github"

// RepoConfig is what a repo can say about the comments the bot posts on it.
//
// Every message is a text/template, executed with templateData.
type RepoConfig struct {
	// Posted on an author's first PR to the repo. Unset means the built-in
	// welcome, linking to the repo's CONTRIBUTING.md.
	Welcome string `yaml:"welcome"`

	// Things returning contributors should hear about, e.g. a new policy. Each
	// one is posted once per author, on their next PR. First-time contributors
	// get the welcome instead and are marked as having seen them all.
	//
	// Retire a notice by deleting it. Never reuse an id: it's what records who
	// has already been told.
	Notices []Notice `yaml:"notices"`
}

type Notice struct {
	ID      string `yaml:"id"`
	Message string `yaml:"message"`
}

type templateData struct {
	Author string
}

// loadRepoConfig reads the repo's config layered over the org's. Either file
// may be missing, and one that can't be read or parsed is logged and treated as
// missing: a typo in the config shouldn't stop the bot from greeting anyone.
//
// Both are read from the default branch. Reading from the PR's head would let
// a PR rewrite what the bot says on it.
func (b *Bot) loadRepoConfig(ctx context.Context, repo *models.Repo) *RepoConfig {
	var org, own *RepoConfig
	if repo.Name != orgConfigRepo {
		org = b.readConfigFile(ctx, repo, orgConfigRepo)
	}
	own = b.readConfigFile(ctx, repo, repo.Name)
	return mergeConfigs(org, own)
}

func (b *Bot) readConfigFile(ctx context.Context, repo *models.Repo, name string) *RepoConfig {
	fields := log.Fields{"repo": repo.Owner + "/" + name, "path": configPath}

	data, err := b.fetchConfigFile(ctx, repo, name)
	if err != nil {
		fields["err"] = errors.StackTrace(err)
		log.Errorf(ctx, "reading bot config failed", fields)
		return nil
	}
	if data == nil {
		return nil
	}

	config, err := parseConfig(data)
	if err != nil {
		fields["err"] = err.Error()
		log.Errorf(ctx, "invalid bot config", fields)
		return nil
	}
	return config
}

// fetchConfigFile returns the file's contents, or nil if it doesn't exist.
//
// The org's `.github` repo is read with the token of the repo the PR is on. If
// the app isn't installed there, that reads as not found.
func (b *Bot) fetchConfigFile(ctx context.Context, repo *models.Repo, name string) ([]byte, error) {
	client, err := b.client(repo)
	if err != nil {
		return nil, err
	}

	file, _, resp, err := client.Repositories.GetContents(ctx, repo.Owner, name, configPath, nil)
	if resp != nil && resp.StatusCode == http.StatusNotFound {
		return nil, nil
	} else if err != nil {
		return nil, errors.WithStack(err)
	}
	if file == nil {
		// A directory where the file should be.
		return nil, errors.New("not a file")
	}

	content, err := file.GetContent()
	if err != nil {
		return nil, errors.WithStack(err)
	}
	return []byte(content), nil
}

// parseConfig rejects unknown keys, so a misspelled one is reported instead of
// silently doing nothing, and checks every message renders.
func parseConfig(data []byte) (*RepoConfig, error) {
	config := new(RepoConfig)

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	err := dec.Decode(config)
	if err == io.EOF {
		// An empty file.
		return config, nil
	} else if err != nil {
		return nil, errors.WithStack(err)
	}

	if config.Welcome != "" {
		err := checkTemplate(config.Welcome)
		if err != nil {
			return nil, errors.Errorf("welcome: %v", err)
		}
	}

	ids := map[string]struct{}{}
	for _, n := range config.Notices {
		if n.ID == "" {
			return nil, errors.New("notice with no id")
		}
		if _, ok := ids[n.ID]; ok {
			return nil, errors.Errorf("duplicate notice id %q", n.ID)
		}
		ids[n.ID] = struct{}{}

		if n.Message == "" {
			return nil, errors.Errorf("notice %q: no message", n.ID)
		}
		err := checkTemplate(n.Message)
		if err != nil {
			return nil, errors.Errorf("notice %q: %v", n.ID, err)
		}
	}

	return config, nil
}

// mergeConfigs layers a repo's config over the org's. The repo's welcome
// replaces the org's. Notices add up, so an org-wide one reaches every repo; a
// repo notice with the same id as an org one replaces it in place.
func mergeConfigs(org, own *RepoConfig) *RepoConfig {
	merged := new(RepoConfig)
	for _, c := range []*RepoConfig{org, own} {
		if c == nil {
			continue
		}
		if c.Welcome != "" {
			merged.Welcome = c.Welcome
		}
	next:
		for _, n := range c.Notices {
			for i := range merged.Notices {
				if merged.Notices[i].ID == n.ID {
					merged.Notices[i] = n
					continue next
				}
			}
			merged.Notices = append(merged.Notices, n)
		}
	}
	return merged
}

// checkTemplate does a trial render: a reference to a field templateData
// doesn't have parses fine and only fails when executed.
func checkTemplate(text string) error {
	_, err := renderTemplate(text, templateData{Author: "octocat"})
	return err
}

func renderTemplate(text string, data templateData) (string, error) {
	tmpl, err := template.New("").Parse(text)
	if err != nil {
		return "", errors.WithStack(err)
	}
	var buf bytes.Buffer
	err = tmpl.Execute(&buf, data)
	if err != nil {
		return "", errors.WithStack(err)
	}
	return buf.String(), nil
}
