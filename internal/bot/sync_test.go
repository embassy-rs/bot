package bot

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	ghapp "embassy.dev/bot/internal/github"
	"embassy.dev/bot/internal/models"
	"github.com/sqlbunny/sqlbunny/runtime/qm"
	"github.com/sqlbunny/sqlbunny/types/null"
)

// fakeGitHub answers API requests by path. Anything not listed is a 404.
type fakeGitHub map[string]string

func (f fakeGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	status := http.StatusOK
	body, ok := f[r.URL.Path]
	if !ok {
		status = http.StatusNotFound
		body = `{"message": "not found"}`
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}

// testApp returns an app whose requests all go to the fake.
func testApp(t *testing.T, fake fakeGitHub) *ghapp.App {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})

	// The app picks up the default transport when it's created.
	old := http.DefaultTransport
	http.DefaultTransport = fake
	defer func() { http.DefaultTransport = old }()

	app, err := ghapp.New(&ghapp.Config{AppID: 1, PrivateKey: string(keyPEM)})
	if err != nil {
		t.Fatal(err)
	}
	return app
}

// If the event closing a PR never reaches us, a sync has to notice it's gone
// from the open ones. Being absent from the list isn't enough to call it closed.
func TestSyncClosesMissedPRs(t *testing.T) {
	ctx := testCtx(t)

	const base = "/repos/test/sync"
	b := &Bot{config: &Config{}, app: testApp(t, fakeGitHub{
		"/app/installations/1/access_tokens": `{"token": "x", "expires_at": "2100-01-01T00:00:00Z"}`,

		base + "/pulls":   `[{"number": 1, "state": "open", "head": {"sha": "aaa"}}]`,
		base + "/pulls/2": `{"number": 2, "state": "closed", "merged": true, "head": {"sha": "bbb"}}`,
		base + "/pulls/3": `{"number": 3, "state": "open", "head": {"sha": "ccc"}}`,

		base + "/commits/aaa/status":     `{"state": "success", "total_count": 1}`,
		base + "/commits/bbb/status":     `{"state": "success", "total_count": 1}`,
		base + "/commits/ccc/status":     `{"state": "success", "total_count": 1}`,
		base + "/commits/aaa/check-runs": `{"total_count": 0, "check_runs": []}`,
		base + "/commits/bbb/check-runs": `{"total_count": 0, "check_runs": []}`,
		base + "/commits/ccc/check-runs": `{"total_count": 0, "check_runs": []}`,
	})}

	repo := &models.Repo{ID: -2, InstallationID: 1, Owner: "test", Name: "sync"}
	err := repo.Upsert(ctx, "(id)", map[models.RepoColumn]string{
		models.RepoColumns.Owner: "EXCLUDED.owner",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		prs, _ := models.PullRequests(qm.Where("repo_id = ?", repo.ID)).All(ctx)
		_ = prs.DeleteAll(ctx)
		_ = repo.Delete(ctx)
	})

	for number := int64(1); number <= 3; number++ {
		pr := &models.PullRequest{
			RepoID:            repo.ID,
			Number:            number,
			State:             models.PRStates.Open,
			CiState:           models.CiStates.Success,
			CreatedAt:         time.Now(),
			IsReviewable:      true,
			FirstReviewableAt: null.TimeFrom(time.Now()),
		}
		err := pr.Insert(ctx)
		if err != nil {
			t.Fatal(err)
		}
	}

	err = b.SyncRepo(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name       string
		number     int64
		state      models.PRState
		reviewable bool
	}{
		{"listed as open", 1, models.PRStates.Open, true},
		{"merged behind our back", 2, models.PRStates.Closed, false},
		{"open but missing from the list", 3, models.PRStates.Open, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			pr, err := models.FindPullRequest(ctx, repo.ID, test.number)
			if err != nil {
				t.Fatal(err)
			}
			if pr.State != test.state || pr.IsReviewable != test.reviewable {
				t.Errorf("got state %v reviewable %v, want %v %v", pr.State, pr.IsReviewable, test.state, test.reviewable)
			}
		})
	}
}
