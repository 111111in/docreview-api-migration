package migration

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"docreview/internal/review"
)

func TestSharedDownstreamRoutesAcrossServices(t *testing.T) {
	root := t.TempDir()
	a, first := fixtures(t, filepath.Join(root, "billing"))
	b, second := fixtures(t, filepath.Join(root, "catalog"))
	a.Provider.GitHub, first.Repository = "Example/billing-api", "Example/billing-api"
	b.Provider.GitHub, second.Repository = "example/catalog-api", "example/catalog-api"
	a.Provider.Docs, b.Provider.Docs = nil, nil
	shared := a.Consumers[0]
	billing := b.Consumers[0]
	catalog := b.Consumers[0]
	catalog.Repo = filepath.Join(root, "catalog-cli")
	copyFixture(t, "event-cli", catalog.Repo)
	initRepo(t, catalog.Repo)
	revisions := make(map[string]string)
	for name, target := range map[string]*Consumer{"portal": &shared, "billing-cli": &billing, "catalog-cli": &catalog} {
		target.Name, target.GitHub, target.Branch = name, "example/"+name, "main"
		target.Checks = []RequiredCheck{{Name: "consumer-contract", App: "github-actions"}}
		code := filepath.Join(target.Repo, "client.go")
		source := readFixtureFile(t, code)
		source = strings.Replace(source, `"event_types"`, `"eventTypes"`, 1)
		source = strings.Replace(source, `"with_content"`, `"withContent"`, 1)
		writeFixtureFile(t, code, source)
		runGit(t, target.Repo, "", "commit", "-qam", "Migrate search request")
		revisions[name] = runGit(t, target.Repo, "", "rev-parse", "HEAD")
	}
	a.Consumers = []Consumer{shared, billing}
	b.Consumers = []Consumer{shared, catalog}
	configPath := filepath.Join(root, "registry.json")
	data, err := json.Marshal(map[string][]Config{"services": {a, b}})
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, configPath, string(data))
	registry, err := LoadRegistry(configPath)
	if err != nil {
		t.Fatal(err)
	}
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
	worker := NewWorker(store, review.Options{Mode: review.Links}, "token")
	handler := NewRegistryHandler(registry, worker, "hook-secret", "review-token")
	for _, pull := range []Pull{first, second} {
		send(t, handler, signedDelivery(pull), http.StatusAccepted)
	}
	unknown := first
	unknown.Repository = "example/unknown"
	send(t, handler, signedDelivery(unknown), http.StatusNoContent)
	list := send(t, handler, reviewRequest(http.MethodGet, "/migrations?provider=example/BILLING-API", ""), http.StatusOK)
	var ids []string
	if err := json.Unmarshal(list.Body.Bytes(), &ids); err != nil || !slices.Equal(ids, []string{first.id()}) {
		t.Fatalf("provider filter returned %s", list.Body)
	}
	for _, pull := range []Pull{first, second} {
		send(t, handler, reviewRequest(http.MethodPost, "/migrations/"+pull.id()+"/retirement", ""), http.StatusAccepted)
	}
	// Waits for the next periodic check in the absence of a downstream event.
	now := time.Now().UTC()
	for range 2 {
		next, _, err := store.nextRetirement(now)
		if err != nil || next == nil {
			t.Fatalf("initial watch not scheduled: %v", err)
		}
		if err := store.finishRetirement(next, retirementResult{state: RetirementBlocked}, now, time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	checkEvent := func(check, branch string) *http.Request {
		return signedSignal("check_run", fmt.Sprintf(`{"action":"completed","repository":{"full_name":"Example/portal"},"check_run":{"id":75,"head_sha":%q,"name":%q,"status":"completed","conclusion":"success","app":{"slug":"github-actions"},"check_suite":{"head_branch":%q}}}`,
			revisions["portal"], check, branch))
	}
	send(t, handler, checkEvent("other-check", "main"), http.StatusNoContent)
	send(t, handler, checkEvent("consumer-contract", "dev"), http.StatusNoContent)
	response := send(t, handler, checkEvent("consumer-contract", "main"), http.StatusAccepted)
	assertScheduled(t, response, 2)
	send(t, handler, checkEvent("consumer-contract", "main"), http.StatusNoContent)
	claimed, _, err := store.nextRetirement(time.Now())
	if err != nil || claimed == nil {
		t.Fatalf("event did not make a check due: %v", err)
	}
	newSignal := signedSignal("push", fmt.Sprintf(`{"repository":{"full_name":"example/portal"},"ref":"refs/heads/main","before":%q,"after":%q}`,
		strings.Repeat("a", 40), revisions["portal"]))
	assertScheduled(t, send(t, handler, newSignal, http.StatusAccepted), 1)
	if err := store.finishRetirement(claimed, retirementResult{state: RetirementReady}, time.Now().UTC(), time.Hour); err != nil {
		t.Fatal(err)
	}
	current, err := store.get(claimed.ID)
	if err != nil || current.Retirement.State != RetirementPending ||
		current.Retirement.Generation == claimed.Retirement.Generation {
		t.Fatalf("an event received during evaluation was lost: %+v %v", current, err)
	}

	slowStarted := make(chan struct{})
	release := make(chan struct{})
	var slowOnce sync.Once
	worker.github.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		parts := strings.Split(r.URL.Path, "/")
		if len(parts) < 6 {
			return nil, fmt.Errorf("unexpected route %s", r.URL.Path)
		}
		switch {
		case parts[4] == "pulls":
			pull := second
			if parts[3] == "billing-api" {
				pull = first
				slowOnce.Do(func() { close(slowStarted) })
				select {
				case <-release:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			} else if parts[3] != "catalog-api" {
				return nil, fmt.Errorf("unregistered upstream %s", r.URL.Path)
			}
			return jsonResponse(t, githubPull{State: "open", Head: githubRef{SHA: pull.Head}, Base: githubRef{SHA: pull.Base}}), nil
		case strings.HasSuffix(r.URL.Path, "/git/ref/heads/main"):
			return jsonResponse(t, map[string]githubRef{"object": {SHA: revisions[parts[3]]}}), nil
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			sha := revisions[parts[3]]
			if parts[5] != sha {
				return nil, fmt.Errorf("wrong check revision %s", r.URL.Path)
			}
			return checkResponse(t, sha, sha), nil
		default:
			return nil, fmt.Errorf("unexpected route %s", r.URL.Path)
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	stop = func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	select {
	case <-slowStarted:
	case <-time.After(15 * time.Second):
		t.Fatal("slow task never started")
	}
	waitReady := func(p Pull) {
		t.Helper()
		m := waitMigration(t, store, p.id(), func(m *Migration) bool { return m.Retirement.State == RetirementReady })
		if len(m.Retirement.Report.Consumers) != 2 || m.Retirement.Report.Consumers[0].Revision != revisions["portal"] {
			t.Fatalf("unexpected shared downstream evidence: %+v", m.Retirement.Report)
		}
	}
	waitReady(second)
	current, err = store.get(first.id())
	if err != nil || current.Retirement.State != RetirementPending {
		t.Fatalf("slow upstream should still be pending: %+v %v", current, err)
	}
	close(release)
	waitReady(first)
	stop()
	stop = nil
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	store = reopened
	handler = NewRegistryHandler(registry, NewWorker(store, review.Options{}, "token"), "hook-secret", "review-token")
	send(t, handler, checkEvent("consumer-contract", "main"), http.StatusNoContent)
	push := signedSignal("push", fmt.Sprintf(`{"repository":{"full_name":"example/billing-cli"},"ref":"refs/heads/main","before":%q,"after":%q}`,
		strings.Repeat("a", 40), revisions["billing-cli"]))
	assertScheduled(t, send(t, handler, push, http.StatusAccepted), 1)
	current, err = store.get(first.id())
	if err != nil || current.Retirement.State != RetirementPending {
		t.Fatalf("exclusive push should schedule billing: %+v %v", current, err)
	}
	current, err = store.get(second.id())
	if err != nil || current.Retirement.State != RetirementReady {
		t.Fatalf("catalog should retain its prior result: %+v %v", current, err)
	}
}

func signedSignal(kind, body string) *http.Request {
	mac := hmac.New(sha256.New, []byte("hook-secret"))
	io.WriteString(mac, body)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/github", strings.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-GitHub-Event", kind)
	return req
}

func assertScheduled(t *testing.T, response *httptest.ResponseRecorder, want int) {
	t.Helper()
	var result struct{ Scheduled int }
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.Scheduled != want {
		t.Fatalf("expected %d scheduled watches, got %s", want, response.Body)
	}
}
