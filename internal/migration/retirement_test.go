package migration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"docreview/internal/review"
)

func TestRetirementWatchResumesAndRefreshesEvidence(t *testing.T) {
	root := t.TempDir()
	config, pull := fixtures(t, root)
	config.Provider.Docs = nil
	config.Consumers = config.Consumers[:1]
	target := &config.Consumers[0]
	target.GitHub, target.Branch = "example/event-cli", "main"
	target.Checks = []RequiredCheck{{Name: "consumer-contract", App: "github-actions"}}
	dir := filepath.Join(root, "state")
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	var stop func()
	defer func() {
		if stop != nil {
			stop()
		}
		store.Close()
	}()

	var revision atomic.Value
	revision.Store(runGit(t, target.Repo, "", "rev-parse", "HEAD"))
	var stale, unavailable atomic.Bool
	newWorker := func() *Worker {
		worker := NewWorker(store, review.Options{Mode: review.Links}, "test-token")
		if err := worker.SetRetirementInterval(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		worker.github.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
			sha := revision.Load().(string)
			switch r.URL.Path {
			case "/repos/example/event-api/pulls/7":
				if unavailable.Load() {
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: http.NoBody}, nil
				}
				head := pull.Head
				if stale.Load() {
					head = strings.Repeat("f", 40)
				}
				return jsonResponse(t, githubPull{State: "open", Head: githubRef{SHA: head}, Base: githubRef{SHA: pull.Base}}), nil
			case "/repos/example/event-cli/git/ref/heads/main":
				return jsonResponse(t, map[string]githubRef{"object": {SHA: sha}}), nil
			default:
				if r.URL.Path == "/repos/example/event-cli/commits/"+sha+"/check-runs" {
					return checkResponse(t, sha, sha), nil
				}
				t.Errorf("unexpected GitHub request %s", r.URL.Path)
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
			}
		})
		return worker
	}
	start := func(worker *Worker) func() {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- worker.Run(ctx) }()
		return func() {
			cancel()
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	}

	worker := newWorker()
	handler := NewHandler(config, worker, "hook-secret", "review-token")
	send(t, handler, signedDelivery(pull), http.StatusAccepted)
	route := "/migrations/" + pull.id() + "/retirement"
	send(t, handler, reviewRequest(http.MethodGet, route, ""), http.StatusNotFound)
	send(t, handler, httptest.NewRequest(http.MethodPost, route, nil), http.StatusUnauthorized)
	send(t, handler, reviewRequest(http.MethodPost, route, ""), http.StatusAccepted)
	send(t, handler, reviewRequest(http.MethodPost, route, ""), http.StatusAccepted)
	stop = start(worker)
	await := func(state RetirementState) *RetirementWatch {
		t.Helper()
		return waitMigration(t, store, pull.id(), func(m *Migration) bool {
			return m.Retirement != nil && m.Retirement.State == state
		}).Retirement
	}
	blocked := await(RetirementBlocked)
	if blocked.Generation != 1 || len(blocked.History) != 2 || blocked.NextCheck.IsZero() ||
		!slices.Contains(blocked.Report.Consumers[0].Blockers, "legacy_or_ambiguous_requests") {
		t.Fatalf("unexpected first evaluation: %+v", blocked)
	}
	stop()
	stop = nil
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(target.Repo, "client.go")
	source := readFixtureFile(t, path)
	source = strings.Replace(source, `"event_types"`, `"eventTypes"`, 1)
	source = strings.Replace(source, `"with_content"`, `"withContent"`, 1)
	writeFixtureFile(t, path, source)
	runGit(t, target.Repo, "", "commit", "-qam", "Migrate search fields")
	sha := runGit(t, target.Repo, "", "rev-parse", "HEAD")
	revision.Store(sha)
	reopened, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	store = reopened
	worker = newWorker()
	handler = NewHandler(config, worker, "hook-secret", "review-token")
	stop = start(worker)
	ready := await(RetirementReady)
	if ready.Report.Consumers[0].Revision != sha || len(ready.History) != 3 {
		t.Fatalf("fresh evidence or history was lost on restart: %+v", ready)
	}
	send(t, handler, reviewRequest(http.MethodGet, route, ""), http.StatusOK)
	unavailable.Store(true)
	send(t, handler, reviewRequest(http.MethodPost, route, ""), http.StatusAccepted)
	outage := await(RetirementUnavailable)
	if outage.Report == nil || outage.Report.Consumers[0].Revision != sha || outage.Reason != "upstream_pr_unavailable" ||
		!outage.ReportAt.Equal(ready.ReportAt) || !outage.CheckedAt.After(outage.ReportAt) {
		t.Fatalf("last evidence and current status must be separate: %+v", outage)
	}
	unavailable.Store(false)
	stale.Store(true)
	send(t, handler, reviewRequest(http.MethodPost, route, ""), http.StatusAccepted)
	superseded := await(RetirementSuperseded)
	if !superseded.NextCheck.IsZero() {
		t.Fatal("an obsolete PR snapshot is still scheduled")
	}
	stop()
	stop = nil
}

func TestPausingRetirementRejectsInFlightResult(t *testing.T) {
	config, pull := fixtures(t, t.TempDir())
	config.Consumers = config.Consumers[:1]
	c := &config.Consumers[0]
	c.GitHub, c.Branch = "example/event-cli", "main"
	c.Checks = []RequiredCheck{{Name: "consumer-contract", App: "github-actions"}}
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id, _, err := store.enqueue(pull, config)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := store.scheduleRetirement(id, true, now); err != nil {
		t.Fatal(err)
	}
	inFlight, _, err := store.nextRetirement(now)
	if err != nil || inFlight == nil {
		t.Fatalf("check not scheduled: %v", err)
	}
	worker := NewWorker(store, review.Options{Mode: review.Links}, "test-token")
	handler := NewHandler(config, worker, "hook-secret", "review-token")
	send(t, handler, reviewRequest(http.MethodDelete, "/migrations/"+id+"/retirement", ""), http.StatusOK)
	if err := store.finishRetirement(inFlight, retirementResult{state: RetirementReady}, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if next, _, err := store.nextRetirement(now.Add(time.Hour)); next != nil || err != nil {
		t.Fatalf("paused watch was rescheduled: %v %v", next, err)
	}
	m, err := store.get(id)
	if err != nil || m.Retirement.State != RetirementPaused || len(m.Retirement.History) != 2 {
		t.Fatalf("the in-flight result overwrote the pause: %+v %v", m, err)
	}
	if _, err := store.scheduleRetirement(id, true, now); err != nil {
		t.Fatal(err)
	}
	if err := store.finishRetirement(inFlight, retirementResult{state: RetirementReady}, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	m, _, err = store.nextRetirement(now)
	if err != nil || m == nil || m.Retirement.State != RetirementPending || m.Retirement.Generation == inFlight.Retirement.Generation {
		t.Fatalf("resume must keep its own pending evaluation: %+v %v", m, err)
	}
}
