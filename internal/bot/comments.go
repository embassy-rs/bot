package bot

import (
	"context"
	"fmt"
	"strings"
	"time"

	"embassy.dev/bot/internal/models"
	"embassy.dev/bot/toolkit/log"
	gh "github.com/google/go-github/v88/github"
	"github.com/sqlbunny/errors"
	"github.com/sqlbunny/sqlbunny/runtime/qm"
)

// welcomeText renders the repo's welcome, or the built-in one if it has none.
func (b *Bot) welcomeText(ctx context.Context, repo *models.Repo, config *RepoConfig, author string) string {
	if config.Welcome != "" {
		text, err := renderTemplate(config.Welcome, templateData{Author: author})
		if err == nil {
			return text
		}
		// Can't happen, parseConfig did a trial render. But if it does, the
		// built-in welcome beats none.
		log.Errorf(ctx, "rendering welcome failed", log.Fields{"err": errors.StackTrace(err)})
	}

	text := fmt.Sprintf("👋 Welcome, @%s, and thanks for opening your first pull request here!", author)

	guide, err := b.contributingURL(ctx, repo)
	if err != nil {
		log.Errorf(ctx, "finding contributor guide failed", log.Fields{"err": errors.StackTrace(err)})
	} else if guide != "" {
		text += fmt.Sprintf("\n\nIf you haven't already, please give the [contributor guide](%s) a read.", guide)
	}
	return text
}

// contributingURL finds the repo's CONTRIBUTING file, wherever GitHub looks for
// it, or "" if it has none.
func (b *Bot) contributingURL(ctx context.Context, repo *models.Repo) (string, error) {
	client, err := b.client(repo)
	if err != nil {
		return "", err
	}
	metrics, _, err := client.Repositories.GetCommunityHealthMetrics(ctx, repo.Owner, repo.Name)
	if err != nil {
		return "", errors.WithStack(err)
	}
	return metrics.GetFiles().GetContributing().GetHTMLURL(), nil
}

// unseenNotices returns the notices the author hasn't been told about yet.
func unseenNotices(ctx context.Context, owner, author string, notices []Notice) ([]Notice, error) {
	rows, err := models.ContributorNotices(
		qm.Where("owner=?", owner),
		qm.Where("author=?", author),
	).All(ctx)
	if err != nil {
		return nil, err
	}

	seen := map[string]struct{}{}
	for _, row := range rows {
		seen[row.NoticeID] = struct{}{}
	}

	var unseen []Notice
	for _, n := range notices {
		if _, ok := seen[n.ID]; !ok {
			unseen = append(unseen, n)
		}
	}
	return unseen, nil
}

// markNoticesSeen records that the author has been told about the notices.
func markNoticesSeen(ctx context.Context, owner, author string, notices []Notice) error {
	now := time.Now()
	for _, n := range notices {
		row := &models.ContributorNotice{
			Owner:      owner,
			Author:     author,
			NoticeID:   n.ID,
			NotifiedAt: now,
		}
		_, err := row.InsertIgnore(ctx, "(owner, author, notice_id)")
		if err != nil {
			return err
		}
	}
	return nil
}

func (b *Bot) draftText() string {
	return fmt.Sprintf(
		"This pull request is a **draft**, so it isn't in the [review queue](%s) yet. "+
			"Mark it as **ready for review** when you'd like someone to look at it.",
		b.config.PublicURL,
	)
}

func (b *Bot) ciText() string {
	return fmt.Sprintf(
		"CI on this pull request is failing, so it isn't in the [review queue](%s) yet. "+
			"A pull request needs passing CI to be queued for review — push a fix and it'll be "+
			"added automatically.",
		b.config.PublicURL,
	)
}

// comment posts a single comment on a PR. Callers combine several paragraphs
// into one body rather than posting several comments, so a first-time
// contributor opening a draft gets one notification instead of two.
func (b *Bot) comment(ctx context.Context, repo *models.Repo, pr *models.PullRequest, parts ...string) error {
	body := strings.Join(parts, "\n\n")

	if b.config.DryRun {
		log.Infof(ctx, "dry run, not commenting", log.Fields{
			"pr":   pr.HTMLURL,
			"body": body,
		})
		return nil
	}

	client, err := b.client(repo)
	if err != nil {
		return err
	}

	_, _, err = client.Issues.CreateComment(ctx, repo.Owner, repo.Name, int(pr.Number), &gh.IssueComment{
		Body: gh.Ptr(body),
	})
	if err != nil {
		return errors.WithStack(err)
	}

	log.Infof(ctx, "commented", log.Fields{"pr": pr.HTMLURL})
	return nil
}

// isFirstPR reports whether this is the author's first PR anywhere under the
// repo's owner. Owner-wide, the same as notices are tracked: someone who has
// contributed to one repo isn't new on the next one, so they get notices they
// haven't seen rather than a welcome that marks those notices seen unposted.
//
// We ask the search API rather than trusting our own table, which only knows
// about open PRs and those opened since the app was installed. The just-opened
// PR may not be indexed yet, so the test is "does any *other* PR by this author
// exist", which is correct whether or not it shows up.
func (b *Bot) isFirstPR(ctx context.Context, repo *models.Repo, pr *models.PullRequest) (bool, error) {
	client, err := b.client(repo)
	if err != nil {
		return false, err
	}

	query := fmt.Sprintf("org:%s type:pr author:%s", repo.Owner, pr.Author)
	res, _, err := client.Search.Issues(ctx, query, &gh.SearchOptions{
		ListOptions: gh.ListOptions{PerPage: 100},
	})
	if err != nil {
		return false, errors.WithStack(err)
	}

	// Compared by URL, not number: the same number exists in every repo.
	for _, issue := range res.Issues {
		if issue.GetHTMLURL() != pr.HTMLURL {
			return false, nil
		}
	}
	return true, nil
}
