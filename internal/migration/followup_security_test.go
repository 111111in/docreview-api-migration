package migration

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"docreview/internal/review"
)

func TestWebhookKeysStayWithinRepository(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pull, service := postgresFixture(7)
	other := service
	other.Provider.GitHub = "example/other"
	registry := Registry{"example/api": service, other.Provider.GitHub: other}
	low, high := strings.Repeat("a", 40), strings.Repeat("b", 40)
	t.Setenv("DOCREVIEW_WEBHOOK_FIRST", low)
	t.Setenv("DOCREVIEW_WEBHOOK_SECOND", high)
	path := filepath.Join(t.TempDir(), "hooks.json")
	if err := os.WriteFile(path, []byte(`{"repositories":{"example/api":"DOCREVIEW_WEBHOOK_FIRST","example/other":"DOCREVIEW_WEBHOOK_SECOND"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	access := LocalAccess("review")
	keys, err := LoadWebhookKeys(path, registry, access)
	if err != nil {
		t.Fatal(err)
	}
	handler := NewScopedHandler(registry, NewWorker(store, review.Options{}, ""), keys, access)
	send := func(secret, repository string) int {
		t.Helper()
		body := fmt.Sprintf(`{"action":"opened","number":%d,"repository":{"full_name":%q},"pull_request":{"head":{"sha":%q},"base":{"sha":%q}}}`,
			pull.Number, repository, pull.Head, pull.Base)
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(body))
		req := httptest.NewRequest(http.MethodPost, "/webhooks/github", strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", "pull_request")
		req.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := send(low, "example/other"); code != http.StatusUnauthorized {
		t.Fatalf("repository mismatch accepted: %d", code)
	}
	if code := send(high, "example/other"); code != http.StatusAccepted {
		t.Fatalf("correct repository key rejected: %d", code)
	}
	t.Setenv("DOCREVIEW_WEBHOOK_SECOND", low)
	if _, err := LoadWebhookKeys(path, registry, access); err == nil {
		t.Fatal("duplicate repository key accepted")
	}
}

func TestLookupBudgetAndFreshCheckRuns(t *testing.T) {
	now := time.Now()
	var limit lookupBudget
	for range 30 {
		if !limit.allow("alice", now) {
			t.Fatal("lookup allowance rejected too early")
		}
	}
	if limit.allow("alice", now) || !limit.allow("bob", now) || !limit.allow("alice", now.Add(time.Minute)) {
		t.Fatal("incorrect lookup limit, identity separation, or reset")
	}
	g := newGitHub("test")
	calls := 0
	ref := strings.Repeat("c", 40)
	g.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return checkResponse(t, ref, ref), nil
		}
		return jsonResponse(t, map[string]any{"total_count": 1, "check_runs": []any{
			map[string]any{"id": 2, "name": "consumer-contract", "head_sha": ref, "status": "in_progress", "app": map[string]string{"slug": "fixture-ci"}},
		}}), nil
	})
	rules := []RequiredCheck{{Name: "consumer-contract", App: "fixture-ci"}}
	ctx := context.WithValue(t.Context(), operatorKey{}, "alice")
	checks, err := g.draftCheckRuns(ctx, "/repos/example/api", ref, rules)
	if err != nil || !allPassed(checks) {
		t.Fatalf("expected passing checks on the first request: %+v %v", checks, err)
	}
	checks, err = g.draftCheckRuns(ctx, "/repos/example/api", ref, rules)
	if err != nil || allPassed(checks) || calls != 2 {
		t.Fatalf("expected an in-progress result after rerun on the same commit: %+v %v, remote calls %d", checks, err, calls)
	}
}

type unreadWebhookBody struct{ t *testing.T }

func (b unreadWebhookBody) Read([]byte) (int, error) {
	b.t.Error("request body read before a budget slot was available")
	return 0, io.EOF
}

func TestWebhookBudgetStopsBeforeReadingBody(t *testing.T) {
	budget := &requestBudget{concurrent: 8, concurrentPerActor: 1}
	h := handler{webhookIngress: budget, webhookPeerSeed: maphash.MakeSeed()}
	r := httptest.NewRequest(http.MethodPost, "/webhooks/github", unreadWebhookBody{t})
	ip, err := webhookAddress(r.RemoteAddr)
	if err != nil {
		t.Fatal(err)
	}
	peer := h.webhookPeer(ip)
	if !budget.acquire(httptest.NewRecorder(), peer, time.Now()) {
		t.Fatal("could not reserve first slot")
	}
	defer budget.release(peer)
	r.Header.Set("X-Hub-Signature-256", "sha256="+strings.Repeat("0", 64))
	w := httptest.NewRecorder()
	h.webhook(w, r)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("expected rate limit with Retry-After, got %d %v", w.Code, w.Header())
	}
}

func TestWebhookVerifiedBudgetIsIndependent(t *testing.T) {
	h := handler{keys: LocalWebhookKey("fixture"), webhookPeerSeed: maphash.MakeSeed(),
		webhookIngress: &requestBudget{concurrent: 8, perActor: 4},
		webhookBudget:  &requestBudget{concurrent: 8, perMinute: 1}}
	body := `{"repository":{"full_name":"example/api"}}`
	mac := hmac.New(sha256.New, []byte("fixture"))
	mac.Write([]byte(body))
	signed := fmt.Sprintf("sha256=%x", mac.Sum(nil))
	for _, tc := range []struct {
		signature string
		status    int
	}{
		{"sha256=" + strings.Repeat("0", 64), http.StatusUnauthorized},
		{signed, http.StatusNoContent},
		{signed, http.StatusTooManyRequests},
	} {
		r := httptest.NewRequest(http.MethodPost, "/webhooks/github", strings.NewReader(body))
		r.Header.Set("X-Hub-Signature-256", tc.signature)
		w := httptest.NewRecorder()
		h.webhook(w, r)
		if w.Code != tc.status {
			t.Fatalf("want %d, got %d", tc.status, w.Code)
		}
	}
}

func TestWebhookSourceGateRunsBeforeBodyRead(t *testing.T) {
	h := NewScopedHandler(nil, nil, LocalWebhookKey("unused"), Access{}, netip.MustParsePrefix("192.0.2.0/24"))
	r := httptest.NewRequest(http.MethodPost, "/webhooks/github", unreadWebhookBody{t})
	r.RemoteAddr = "198.51.100.7:8080"
	r.Header.Set("X-Forwarded-For", "192.0.2.20")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("expected direct-peer restriction, got %d", w.Code)
	}
}

type rejectJobResult struct {
	StateStore
	rejected bool
}

func (s *rejectJobResult) editClaimed(id string, job *Job, edit func(*Job) error) error {
	if !s.rejected {
		s.rejected = true
		return errInvalidSnapshot
	}
	return s.StateStore.editClaimed(id, job, edit)
}

func TestRejectedResultLeavesQueueAvailable(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pull, config := postgresFixture(11)
	if _, _, err := store.enqueue(pull, config); err != nil {
		t.Fatal(err)
	}
	pull.Number++
	if _, _, err := store.enqueue(pull, config); err != nil {
		t.Fatal(err)
	}
	migration, job, err := store.claim()
	if err != nil || job == nil {
		t.Fatalf("claim: %v", err)
	}
	worker := NewWorker(&rejectJobResult{StateStore: store}, review.Options{}, "")
	job.Report = json.RawMessage(`{"evidence":"sample"}`)
	job.transition(Ready, "verified")
	if err := worker.persistJobResult(migration.ID, job); err != nil {
		t.Fatal(err)
	}
	if job.Status != Failed || len(job.Report) != 0 {
		t.Fatalf("expected minimal failed state, got %+v", job)
	}
	next, _, err := store.claim()
	if err != nil || next == nil || next.ID != pull.id() {
		t.Fatalf("expected next task to remain claimable: %+v, %v", next, err)
	}
}

func TestEvidenceSizeAndCancellation(t *testing.T) {
	m := &Migration{Jobs: []Job{{Name: "client", Report: json.RawMessage(`{"report":true}`)}}}
	if _, err := prepareEvidence(t.Context(), m, len(m.Jobs[0].Report)); !errors.Is(err, errEvidenceTooLarge) {
		t.Fatalf("the size budget must include the evidence manifest: %v", err)
	}
	entries, err := prepareEvidence(t.Context(), m, 4096)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := writeEvidence(ctx, io.Discard, entries); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled ZIP export, got %v", err)
	}
}

func TestMirrorDiskBudget(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "pack"), []byte("1234"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := mirrorUsage(t.Context(), root.FS(), 4); !errors.Is(err, errMirrorBudget) {
		t.Fatalf("mirror budget is not enforced: %v", err)
	}
	if bytes, err := mirrorUsage(t.Context(), root.FS(), 5); err != nil || bytes != 4 {
		t.Fatalf("incorrect mirror size accounting: %d, %v", bytes, err)
	}
}

func TestMirrorFetchUsesSharedDiskLock(t *testing.T) {
	remote, mirror := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(remote, "README.md"), []byte("fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	initRepo(t, remote)
	expect := runGit(t, remote, "", "rev-parse", "HEAD")
	runGit(t, mirror, "", "init", "--bare", "--quiet")
	if err := fetchMirror(t.Context(), mirror, remote, "HEAD:refs/heads/fixture"); err != nil {
		t.Fatal(err)
	}
	if actual := runGit(t, mirror, "", "rev-parse", "refs/heads/fixture"); actual != expect {
		t.Fatalf("fetched %q, expected %q", actual, expect)
	}
	lock, err := lockDirectory(filepath.Join(mirror, "docreview-fetch.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := fetchMirror(t.Context(), mirror, remote, "HEAD:refs/heads/second"); err == nil {
		t.Fatal("fetch proceeded while another writer held the mirror lock")
	}
}

func TestLocalArtifactRetention(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	testArtifactRetention(t, store)
}

func TestPostgresArtifactRetention(t *testing.T) {
	_, store, _ := postgresTestStores(t)
	testArtifactRetention(t, store)
}

func testArtifactRetention(t *testing.T, store StateStore) {
	t.Helper()
	pull, config := postgresFixture(7)
	id, _, err := store.enqueue(pull, config)
	if err != nil {
		t.Fatal(err)
	}
	_, job, err := store.claim()
	if err != nil || job == nil {
		t.Fatalf("could not claim migration: %v", err)
	}
	const patchHash = "evidence hash"
	if err := store.editClaimed(id, job, func(j *Job) error {
		j.Patch, j.PatchSHA, j.Report = "patch", patchHash, json.RawMessage(`{"findings":[]}`)
		j.transition(Ready, "ready")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	if count, err := store.pruneEvidence(t.Context(), future, future, 16); err != nil || count != 0 {
		t.Fatalf("pending approval lost artifacts: %d, %v", count, err)
	}
	if err := store.edit(id, "client", func(job *Job) error {
		job.transition(Approved, "approved")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if count, err := store.pruneEvidence(t.Context(), future, future, 16); err != nil || count != 1 {
		t.Fatalf("terminal artifacts not expired: %d, %v", count, err)
	}
	m, err := store.get(id)
	if err != nil || m.Jobs[0].Patch != "" || len(m.Jobs[0].Report) != 0 || m.Jobs[0].PatchSHA != patchHash ||
		len(m.Jobs[0].Audit) < 2 || m.EvidenceExpiredAt.IsZero() {
		t.Fatalf("compaction did not preserve approval metadata: %+v, %v", m, err)
	}
	if replayed, created, err := store.enqueue(pull, config); err != nil || created || replayed != id {
		t.Fatalf("expired snapshot lost deduplication: %s %t %v", replayed, created, err)
	}
}
