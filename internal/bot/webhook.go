package bot

import (
	"context"
	"net/http"
	"strings"
	"time"

	"embassy.dev/bot/internal/models"
	"embassy.dev/bot/toolkit/log"
	gh "github.com/google/go-github/v88/github"
	"github.com/sqlbunny/errors"
	"github.com/sqlbunny/sqlbunny/runtime/bunny"
	"github.com/sqlbunny/sqlbunny/runtime/qm"
	"github.com/sqlbunny/sqlbunny/types/null"
)

// Webhook returns the handler for GitHub's deliveries.
//
// It replies 200 as long as the event was understood; a handler error is logged
// and turned into a 500, which shows up as a failed delivery in the app's
// settings page and can be redelivered by hand. Everything a handler does is
// idempotent, so redelivery is safe.
func (b *Bot) Webhook(secret string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()

		payload, err := gh.ValidatePayload(r, []byte(secret))
		if err != nil {
			log.Warnf(ctx, "webhook signature validation failed", log.Fields{"err": err.Error()})
			http.Error(w, "invalid signature", http.StatusUnauthorized)
			return
		}

		eventType := gh.WebHookType(r)
		event, err := gh.ParseWebHook(eventType, payload)
		if err != nil {
			log.Warnf(ctx, "webhook parse failed", log.Fields{"err": err.Error(), "event": eventType})
			http.Error(w, "invalid payload", http.StatusBadRequest)
			return
		}

		ctx = log.With(ctx, log.Fields{
			"event":    eventType,
			"delivery": gh.DeliveryID(r),
		})

		if err := b.HandleEvent(ctx, event); err != nil {
			log.Error(ctx, errors.StackTrace(err))
			http.Error(w, "handler failed", http.StatusInternalServerError)
			return
		}

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}
}

// HandleEvent dispatches one parsed webhook payload.
//
// Handling is serialized: several events for the same PR (say, a status landing
// at the same moment as a ready_for_review) would otherwise read-modify-write
// the same row concurrently and lose an update. The event rate here is a
// handful per minute, so a plain mutex is cheaper than getting row locking
// right. It does mean one slow GitHub API call holds up the next event.
func (b *Bot) HandleEvent(ctx context.Context, event any) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	switch e := event.(type) {
	case *gh.PullRequestEvent:
		return b.handlePullRequest(ctx, e)
	case *gh.StatusEvent:
		return b.handleStatus(ctx, e)
	case *gh.CheckRunEvent:
		return b.handleCheckRun(ctx, e)
	case *gh.CheckSuiteEvent:
		return b.handleCheckSuite(ctx, e)
	case *gh.InstallationEvent:
		return b.handleInstallation(ctx, e)
	case *gh.InstallationRepositoriesEvent:
		return b.handleInstallationRepositories(ctx, e)
	case *gh.PingEvent:
		log.Info(ctx, "ping")
		return nil
	default:
		log.Info(ctx, "ignoring event")
		return nil
	}
}

func (b *Bot) handlePullRequest(ctx context.Context, e *gh.PullRequestEvent) error {
	repo, err := b.upsertRepo(ctx, e.GetRepo(), e.GetInstallation().GetID())
	if err != nil {
		return err
	}

	ghpr := e.GetPullRequest()
	number := int64(ghpr.GetNumber())

	ctx = log.With(ctx, log.Fields{"action": e.GetAction(), "pr": ghpr.GetHTMLURL()})

	pr, err := models.FindPullRequest(ctx, repo.ID, number)
	isNew := false
	switch {
	case bunny.IsErrNoRows(err):
		isNew = true
		pr = &models.PullRequest{
			RepoID:    repo.ID,
			Number:    number,
			CreatedAt: ghpr.GetCreatedAt().Time,
		}
	case err != nil:
		return err
	}

	shaChanged := pr.HeadSha != ghpr.GetHead().GetSHA()

	pr.Title = ghpr.GetTitle()
	pr.Author = ghpr.GetUser().GetLogin()
	pr.HTMLURL = ghpr.GetHTMLURL()
	pr.HeadSha = ghpr.GetHead().GetSHA()
	pr.IsDraft = ghpr.GetDraft()
	pr.State = prState(ghpr.GetState())
	pr.UpdatedAt = time.Now()

	if isNew {
		err := pr.Insert(ctx)
		if err != nil {
			return err
		}
	}

	err = syncLabels(ctx, repo, pr, ghpr)
	if err != nil {
		return err
	}

	if isNew || shaChanged || pr.CiState == models.CiStates.Unknown {
		state, err := b.fetchCIState(ctx, repo, pr.HeadSha)
		if err != nil {
			return err
		}
		pr.CiState = state
	}

	if e.GetAction() == "opened" {
		// A failure here shouldn't cost us the queue update below, and there's
		// nothing to retry against: greet only runs on `opened`.
		if err := b.greet(ctx, repo, pr, ghpr); err != nil {
			log.Errorf(ctx, "greeting failed", log.Fields{"err": errors.StackTrace(err)})
		}
	}

	// Draft, closed and reopened all change whether the notice applies, so the
	// clock is recomputed here rather than per action. A draft marked ready for
	// review while red gets its grace period from that moment.
	b.armCICheck(pr)

	return b.reconcile(ctx, pr)
}

// greet posts the welcome or any notices the author hasn't seen, and the draft
// notice. They all go in a single comment, so a first-time contributor opening
// a draft isn't greeted twice.
func (b *Bot) greet(ctx context.Context, repo *models.Repo, pr *models.PullRequest, ghpr *gh.PullRequest) error {
	if isBot(ghpr.GetUser()) {
		return nil
	}

	var (
		parts   []string
		welcome bool
		draft   bool
		// Notices to record as seen once the comment is posted. For a
		// first-time contributor that's all of them, unposted: the welcome
		// points them at the current state of things already.
		notices []Notice
	)

	// A redelivered `opened` for a PR already welcomed has nothing more to
	// say. One from a returning contributor goes through again, but by then
	// its notices are recorded as seen.
	if !pr.WelcomedAt.Valid {
		first, err := b.isFirstPR(ctx, repo, pr)
		if err != nil {
			// Search is flaky and rate-limited; a missed welcome or notice is
			// better than a wrong one, and better than dropping the draft
			// notice too. A returning contributor gets the notices on their
			// next PR.
			log.Errorf(ctx, "first-PR check failed", log.Fields{"err": errors.StackTrace(err)})
		} else {
			config := b.loadRepoConfig(ctx, repo)
			if first {
				parts = append(parts, b.welcomeText(ctx, repo, config, pr.Author))
				welcome = true
				notices = config.Notices
			} else {
				unseen, err := unseenNotices(ctx, repo.Owner, pr.Author, config.Notices)
				if err != nil {
					return err
				}
				for _, n := range unseen {
					text, err := renderTemplate(n.Message, templateData{Author: pr.Author})
					if err != nil {
						// Can't happen, parseConfig did a trial render.
						log.Errorf(ctx, "rendering notice failed", log.Fields{
							"notice": n.ID,
							"err":    errors.StackTrace(err),
						})
						continue
					}
					parts = append(parts, text)
					notices = append(notices, n)
				}
			}
		}
	}

	if pr.IsDraft && !pr.DraftNotifiedAt.Valid {
		parts = append(parts, b.draftText())
		draft = true
	}

	if len(parts) == 0 {
		return nil
	}

	if err := b.comment(ctx, repo, pr, parts...); err != nil {
		return err
	}

	// Only marked as said once it actually got said.
	now := time.Now()
	if welcome {
		pr.WelcomedAt = null.TimeFrom(now)
	}
	if draft {
		pr.DraftNotifiedAt = null.TimeFrom(now)
	}
	return markNoticesSeen(ctx, repo.Owner, pr.Author, notices)
}

// handleStatus reacts to old-style commit statuses, the way embassy's CI
// reports.
func (b *Bot) handleStatus(ctx context.Context, e *gh.StatusEvent) error {
	repo, err := b.upsertRepo(ctx, e.GetRepo(), e.GetInstallation().GetID())
	if err != nil {
		return err
	}
	return b.updateCI(ctx, repo, e.GetSHA())
}

// handleCheckRun reacts to check runs, the way GitHub Actions reports.
//
// This is chattier than statuses -- one event per job, twice (created and
// completed) -- and each one costs a re-read. Fine at this event rate, and
// worth it for noticing a failure as it happens rather than when the whole
// suite finishes.
func (b *Bot) handleCheckRun(ctx context.Context, e *gh.CheckRunEvent) error {
	repo, err := b.upsertRepo(ctx, e.GetRepo(), e.GetInstallation().GetID())
	if err != nil {
		return err
	}
	return b.updateCI(ctx, repo, e.GetCheckRun().GetHeadSHA())
}

// handleCheckSuite reacts to a whole suite of check runs finishing.
//
// The app isn't subscribed to check_suite as things stand, so this never fires;
// it's here so that trading check_run's per-job chatter for one event per suite
// is a change in the app's settings and nothing else. Subscribing to both is
// harmless too -- updateCI re-reads the state either way, so the second look
// costs an API call and finds the same answer.
func (b *Bot) handleCheckSuite(ctx context.Context, e *gh.CheckSuiteEvent) error {
	repo, err := b.upsertRepo(ctx, e.GetRepo(), e.GetInstallation().GetID())
	if err != nil {
		return err
	}
	return b.updateCI(ctx, repo, e.GetCheckSuite().GetHeadSHA())
}

// updateCI re-reads a sha's CI state and reconciles every PR sitting on it.
//
// The events that get us here each carry one context's or one job's result, but
// queue membership depends on all of them together, so the state is re-read
// rather than taken from the payload.
func (b *Bot) updateCI(ctx context.Context, repo *models.Repo, sha string) error {
	if sha == "" {
		return nil
	}

	prs, err := models.PullRequests(
		qm.Where("repo_id = ? and head_sha = ?", repo.ID, sha),
	).All(ctx)
	if err != nil {
		return err
	}
	if len(prs) == 0 {
		return nil
	}

	state, err := b.fetchCIState(ctx, repo, sha)
	if err != nil {
		return err
	}

	for _, pr := range prs {
		pr.CiState = state
		b.armCICheck(pr)
		if err := b.reconcile(ctx, pr); err != nil {
			return err
		}
	}
	return nil
}

func (b *Bot) handleInstallation(ctx context.Context, e *gh.InstallationEvent) error {
	switch e.GetAction() {
	case "created", "unsuspend", "new_permissions_accepted":
		return b.addRepos(ctx, e.Repositories, e.GetInstallation().GetID())
	case "deleted", "suspend":
		for _, r := range e.Repositories {
			if err := b.forgetRepo(ctx, r.GetID()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (b *Bot) handleInstallationRepositories(ctx context.Context, e *gh.InstallationRepositoriesEvent) error {
	err := b.addRepos(ctx, e.RepositoriesAdded, e.GetInstallation().GetID())
	if err != nil {
		return err
	}
	for _, r := range e.RepositoriesRemoved {
		if err := b.forgetRepo(ctx, r.GetID()); err != nil {
			return err
		}
	}
	return nil
}

// addRepos records the repos, then backfills them in the background.
//
// Only the recording happens inline: the backfill is a couple of GitHub API
// calls per open PR, which on a repo of any size takes far longer than the ten
// seconds GitHub gives a webhook delivery before it hangs up and cancels the
// request, leaving the sync half done. Nothing else in the event needs to wait
// for it, so the delivery returns as soon as the rows exist.
func (b *Bot) addRepos(ctx context.Context, ghrepos []*gh.Repository, installationID int64) error {
	var repos models.RepoSlice
	for _, r := range ghrepos {
		repo, err := b.upsertRepo(ctx, r, installationID)
		if err != nil {
			return err
		}
		repos = append(repos, repo)
	}
	b.syncReposAsync(ctx, repos)
	return nil
}

func (b *Bot) forgetRepo(ctx context.Context, repoID int64) error {
	repo, err := models.FindRepo(ctx, repoID)
	if bunny.IsErrNoRows(err) {
		return nil
	} else if err != nil {
		return err
	}

	prs, err := models.PullRequests(qm.Where("repo_id = ?", repoID)).All(ctx)
	if err != nil {
		return err
	}
	err = prs.DeleteAll(ctx)
	if err != nil {
		return err
	}

	labels, err := models.Labels(qm.Where("repo_id = ?", repoID)).All(ctx)
	if err != nil {
		return err
	}
	err = labels.DeleteAll(ctx)
	if err != nil {
		return err
	}

	err = repo.Delete(ctx)
	if err != nil {
		return err
	}

	log.Infof(ctx, "forgot repo", log.Fields{"repo": repo.Owner + "/" + repo.Name})
	return nil
}

func prState(s string) models.PRState {
	if s == "closed" {
		return models.PRStates.Closed
	}
	return models.PRStates.Open
}

func isBot(u *gh.User) bool {
	return u.GetType() == "Bot" || strings.HasSuffix(u.GetLogin(), "[bot]")
}
