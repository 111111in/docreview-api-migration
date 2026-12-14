package migration

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"docreview/internal/impact"
	"docreview/internal/review"
)

func TestMigrationSurvivesRestartAndReviewsEvidence(t *testing.T) {
	workspace := t.TempDir()
	c, pull := fixtures(t, workspace)
	state := filepath.Join(workspace, "state")
	store, err := OpenStore(state)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if store != nil {
			store.Close()
		}
	}()
	if duplicate, err := OpenStore(state); err == nil {
		duplicate.Close()
		t.Fatal("second store acquired state directory")
	}
	newService := func() (*Worker, http.Handler) {
		worker := NewWorker(store, review.Options{Mode: review.Links}, "")
		return worker, NewHandler(c, worker, "hook-secret", "review-token")
	}
	_, handler := newService()
	event := signedDelivery(pull)
	invalid := signedDelivery(pull)
	invalid.Header.Set("X-Hub-Signature-256", "sha256="+strings.Repeat("0", 64))
	send(t, handler, invalid, http.StatusUnauthorized)
	p := pull
	p.Repository = "other/project"
	send(t, handler, signedDelivery(p), http.StatusNoContent)
	initial := send(t, handler, event, http.StatusAccepted)
	id := initial.Header().Get("Location")
	if id != "/migrations/"+pull.id() {
		t.Fatalf("unexpected migration %q", id)
	}
	send(t, handler, signedDelivery(pull), http.StatusOK)
	req := httptest.NewRequest(http.MethodGet, id, nil)
	send(t, handler, req, http.StatusUnauthorized)

	// Persist a claimed job and shut down before its analysis can finish.
	_, interrupted, err := store.claim()
	if err != nil || interrupted == nil || interrupted.Name != "provider-docs" {
		t.Fatalf("claim before restart: %v, %v", interrupted, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenStore(state)
	if err != nil {
		t.Fatal(err)
	}
	worker, handler := newService()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	result := waitMigration(t, store, pull.id(), func(m *Migration) bool {
		for _, job := range m.Jobs {
			if job.Status == Queued || job.Status == Analyzing {
				return false
			}
		}
		return true
	})
	provider, eventCLI, weekly := result.Jobs[0], result.Jobs[1], result.Jobs[2]
	if provider.Status != Ready || provider.Attempts != 2 || eventCLI.Status != Ready ||
		weekly.Status != Manual || result.Jobs[3].Status != Failed {
		t.Fatalf("unexpected statuses: %s (%d attempts), %s, %s, %s\n%s\n%s\n%s", provider.Status, provider.Attempts,
			eventCLI.Status, weekly.Status, result.Jobs[3].Status, provider.Error, eventCLI.Error, weekly.Error)
	}
	if !strings.Contains(string(weekly.Report), "manual_review") || !strings.Contains(eventCLI.Patch, `"eventTypes":`) {
		t.Fatalf("missing impact evidence: %s\n%s", weekly.Report, eventCLI.Patch)
	}
	list := send(t, handler, reviewRequest(http.MethodGet, "/migrations", ""), http.StatusOK)
	var ids []string
	if err := json.Unmarshal(list.Body.Bytes(), &ids); err != nil || len(ids) != 1 {
		t.Fatalf("duplicate migrations: %s", list.Body)
	}
	status := send(t, handler, reviewRequest(http.MethodGet, id, ""), http.StatusOK)
	var response struct {
		Jobs []struct {
			Error string
		}
	}
	if err := json.Unmarshal(status.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Jobs) != 4 || response.Jobs[3].Error != statusReason(Failed) || strings.Contains(response.Jobs[3].Error, workspace) {
		t.Fatal("migration status exposed internal analysis diagnostics or omitted the failure summary")
	}
	jobURL := id + "/jobs/event-cli"
	patch := send(t, handler, reviewRequest(http.MethodGet, jobURL+"/patch", ""), http.StatusOK)
	report := send(t, handler, reviewRequest(http.MethodGet, jobURL+"/report", ""), http.StatusOK)
	if patch.Body.String() != eventCLI.Patch || !json.Valid(report.Body.Bytes()) {
		t.Fatal("incorrect review artifacts")
	}
	approval := func(job Job, hash string) string {
		return fmt.Sprintf(`{"revision":%q,"patch_sha256":%q}`, job.Revision, hash)
	}
	send(t, handler, reviewRequest(http.MethodPost, jobURL+"/approve", approval(eventCLI, strings.Repeat("0", 64))), http.StatusConflict)
	send(t, handler, reviewRequest(http.MethodPost, id+"/jobs/weekly-report/approve", approval(weekly, weekly.PatchSHA)), http.StatusConflict)
	send(t, handler, reviewRequest(http.MethodPost, jobURL+"/approve", approval(eventCLI, eventCLI.PatchSHA)), http.StatusAccepted)
	send(t, handler, reviewRequest(http.MethodPost, jobURL+"/approve", approval(eventCLI, eventCLI.PatchSHA)), http.StatusAccepted)
	take := waitMigration(t, store, pull.id(), func(m *Migration) bool { return m.Jobs[1].Status == Approved })
	if len(take.Jobs[1].Audit) != len(eventCLI.Audit)+1 {
		t.Fatal("approval was not idempotent")
	}

	// The untouched downstream fails against v2, and the approved patch preserves behavior.
	testClient(t, eventCLI.Target.Repo, false)
	runGit(t, eventCLI.Target.Repo, eventCLI.Patch, "apply", "-")
	testClient(t, eventCLI.Target.Repo, true)

	// Retry only the failed registration after its Git snapshot becomes available.
	missing := result.Jobs[3].Target.Repo
	copyFixture(t, "event-cli", missing)
	initRepo(t, missing)
	send(t, handler, reviewRequest(http.MethodPost, id+"/jobs/later/retry", ""), http.StatusAccepted)
	retried := waitMigration(t, store, pull.id(), func(m *Migration) bool { return m.Jobs[3].Status == Ready })
	if retried.Jobs[3].Attempts != 2 || retried.Jobs[1].Attempts != 1 {
		t.Fatalf("retry changed the wrong attempts: %d and %d", retried.Jobs[3].Attempts, retried.Jobs[1].Attempts)
	}
}

func fixtures(t *testing.T, dir string) (Config, Pull) {
	t.Helper()
	provider := filepath.Join(dir, "provider", "head")
	copyFixture(t, filepath.Join("provider", "head"), provider)
	baseSpec, err := os.ReadFile(filepath.Join("..", "..", "examples", "impact", "provider", "base", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	spec := filepath.Join(provider, "openapi.yaml")
	headSpec, err := os.ReadFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	write := func(data []byte) {
		t.Helper()
		if err := os.WriteFile(spec, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(baseSpec)
	initRepo(t, provider)
	base := runGit(t, provider, "", "rev-parse", "HEAD")
	write(headSpec)
	runGit(t, provider, "", "commit", "-qam", "Rename request keys")
	head := runGit(t, provider, "", "rev-parse", "HEAD")
	c := Config{Provider: Provider{Repo: provider, GitHub: "example/event-api", Spec: "openapi.yaml", Docs: []string{"README.md"}}}
	for _, name := range []string{"event-cli", "weekly-report", "later"} {
		repo := filepath.Join(dir, name)
		if name != "later" {
			copyFixture(t, name, repo)
			initRepo(t, repo)
		}
		c.Consumers = append(c.Consumers, Consumer{BuildTargets: []impact.BuildTarget{{GOOS: "linux", GOARCH: "amd64"}}, Consumer: impact.Consumer{
			Name: name, Repo: repo, Ref: "main", Roots: []string{"."}, OriginParams: []string{"svixURL"},
		}})
	}
	return c, Pull{Repository: c.Provider.GitHub, Number: 7, Base: base, Head: head}
}

func copyFixture(t *testing.T, name, dest string) {
	t.Helper()
	if err := os.CopyFS(dest, os.DirFS(filepath.Join("..", "..", "examples", "impact", name))); err != nil {
		t.Fatal(err)
	}
}

func initRepo(t *testing.T, dir string) {
	t.Helper()
	runGit(t, dir, "", "init", "-q", "--initial-branch=main")
	runGit(t, dir, "", "add", ".")
	runGit(t, dir, "", "commit", "-qm", "Fixture snapshot")
}

func runGit(t *testing.T, repo, input string, args ...string) string {
	t.Helper()
	config := []string{"-c", "user.name=Test", "-c", "user.email=fixture@example.test", "-c", "commit.gpgsign=false",
		"-c", "core.autocrlf=false", "-c", "core.hooksPath=" + filepath.Join(repo, "disabled-hooks")}
	out, err := git(t.Context(), repo, input, append(config, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func testClient(t *testing.T, repo string, wantPass bool) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "go", "-C", repo, "test", "-count=1", "./...")
	cmd.Env = append(os.Environ(), "GOWORK=off")
	output, err := cmd.CombinedOutput()
	if wantPass && err != nil || !wantPass && (err == nil || !strings.Contains(string(output), "MIGRATION_REQUIRED")) {
		t.Fatalf("unexpected client result (pass want %t): %s %v", wantPass, output, err)
	}
}

func signedDelivery(p Pull) *http.Request {
	body := fmt.Sprintf(`{"action":"opened","number":%d,"repository":{"full_name":%q},"pull_request":{"base":{"sha":%q},"head":{"sha":%q}}}`,
		p.Number, p.Repository, p.Base, p.Head)
	mac := hmac.New(sha256.New, []byte("hook-secret"))
	io.WriteString(mac, body)
	req := httptest.NewRequest(http.MethodPost, "/webhooks/github", strings.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-GitHub-Event", "pull_request")
	return req
}

func reviewRequest(method, path, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer review-token")
	return req
}

func send(t *testing.T, handler http.Handler, req *http.Request, status int) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, req)
	if w.Code != status {
		t.Fatalf("%s %s: got HTTP %d want %d. %s", req.Method, req.URL.Path, w.Code, status, w.Body)
	}
	return w
}

func waitMigration(t *testing.T, store *Store, id string, ready func(*Migration) bool) *Migration {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		m, err := store.get(id)
		if err == nil && ready(m) {
			return m
		}
		if err != nil && !errors.Is(err, errNotFound) {
			t.Fatal(err)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			data, _ := json.Marshal(m)
			t.Fatalf("migration timed out: %s", data)
		}
	}
}
