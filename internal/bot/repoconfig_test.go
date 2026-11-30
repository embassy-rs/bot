package bot

import (
	"reflect"
	"testing"

	"embassy.dev/bot/internal/models"
	"github.com/sqlbunny/sqlbunny/runtime/qm"
)

func TestParseConfig(t *testing.T) {
	config, err := parseConfig([]byte(`
welcome: |
  Hi @{{.Author}}!
notices:
  - id: ai-policy
    message: We have an AI policy now.
`))
	if err != nil {
		t.Fatal(err)
	}
	want := &RepoConfig{
		Welcome: "Hi @{{.Author}}!\n",
		Notices: []Notice{{ID: "ai-policy", Message: "We have an AI policy now."}},
	}
	if !reflect.DeepEqual(config, want) {
		t.Fatalf("got %+v, want %+v", config, want)
	}

	text, err := renderTemplate(config.Welcome, templateData{Author: "octocat"})
	if err != nil {
		t.Fatal(err)
	}
	if text != "Hi @octocat!\n" {
		t.Fatalf("got %q", text)
	}
}

func TestParseConfigEmpty(t *testing.T) {
	config, err := parseConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(config, &RepoConfig{}) {
		t.Fatalf("got %+v", config)
	}
}

func TestParseConfigInvalid(t *testing.T) {
	for name, data := range map[string]string{
		"unknown key":      "welcom: hi",
		"bad template":     "welcome: '{{.Author'",
		"unknown field":    "welcome: '{{.Login}}'",
		"notice no id":     "notices: [{message: hi}]",
		"notice no msg":    "notices: [{id: a}]",
		"duplicate notice": "notices: [{id: a, message: hi}, {id: a, message: ho}]",
	} {
		_, err := parseConfig([]byte(data))
		if err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestMergeConfigs(t *testing.T) {
	org := &RepoConfig{
		Welcome: "org welcome",
		Notices: []Notice{{ID: "a", Message: "org a"}, {ID: "b", Message: "org b"}},
	}
	own := &RepoConfig{
		Notices: []Notice{{ID: "a", Message: "own a"}, {ID: "c", Message: "own c"}},
	}

	got := mergeConfigs(org, own)
	want := &RepoConfig{
		Welcome: "org welcome",
		Notices: []Notice{{ID: "a", Message: "own a"}, {ID: "b", Message: "org b"}, {ID: "c", Message: "own c"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	own.Welcome = "own welcome"
	if got := mergeConfigs(org, own); got.Welcome != "own welcome" {
		t.Fatalf("repo welcome should win, got %q", got.Welcome)
	}

	if got := mergeConfigs(nil, nil); !reflect.DeepEqual(got, &RepoConfig{}) {
		t.Fatalf("got %+v", got)
	}
}

// Notices are recorded per owner and author, so one seen on one repo counts as
// seen on all of the owner's repos, and marking is idempotent.
func TestNoticesSeen(t *testing.T) {
	ctx := testCtx(t)

	const owner, author = "test-owner", "test-author"
	t.Cleanup(func() {
		_ = models.ContributorNotices(qm.Where("owner=?", owner)).DeleteAll(ctx)
	})

	notices := []Notice{{ID: "a", Message: "a"}, {ID: "b", Message: "b"}}

	unseen, err := unseenNotices(ctx, owner, author, notices)
	if err != nil {
		t.Fatal(err)
	}
	if len(unseen) != 2 {
		t.Fatalf("want both unseen, got %+v", unseen)
	}

	for range 2 {
		err = markNoticesSeen(ctx, owner, author, notices[:1])
		if err != nil {
			t.Fatal(err)
		}
	}

	unseen, err = unseenNotices(ctx, owner, author, notices)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(unseen, notices[1:]) {
		t.Fatalf("want only b unseen, got %+v", unseen)
	}

	unseen, err = unseenNotices(ctx, owner, "someone-else", notices)
	if err != nil {
		t.Fatal(err)
	}
	if len(unseen) != 2 {
		t.Fatalf("another author's notices are separate, got %+v", unseen)
	}
}
