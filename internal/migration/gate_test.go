package migration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"docreview/internal/impact"
)

func TestRetirementGateRequiresManualReviewForUnverifiedRequestObject(t *testing.T) {
	provider := t.TempDir()
	spec := filepath.Join(provider, "openapi.yaml")
	const prefix = `{"openapi":"3.1.0","paths":{"/submit":{"post":{"requestBody":{"content":{"application/json":{"schema":`
	const suffix = `}}}}}}}`
	writeFixtureFile(t, spec, prefix+`{"type":"object","properties":{"previous":{"type":"string"}}}`+suffix)
	initRepo(t, provider)
	base := runGit(t, provider, "", "rev-parse", "HEAD")
	writeFixtureFile(t, spec, prefix+`{"allOf":[{"type":"object","properties":{"replacement":{"type":"string"}}}]}`+suffix)
	runGit(t, provider, "", "commit", "-qam", "Use a composed request schema")
	head := runGit(t, provider, "", "rev-parse", "HEAD")
	_, config := postgresFixture(1)
	config.Provider.Repo = provider
	g := newGitHub("")
	g.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("unverified provider must block before contacting GitHub: %s", r.URL)
		return nil, nil
	})
	report, err := checkRetirement(t.Context(), config, base, head, g)
	if err != nil || report.Ready || !slices.Equal(report.UnverifiedOperations, []string{"POST /submit"}) {
		t.Fatalf("expected blocked retirement with the operation listed: %+v %v", report, err)
	}
}

func TestRetirementGateRequiresCleanMergedCodeAndExactCI(t *testing.T) {
	ctx := t.Context()
	config, original := fixtures(t, t.TempDir())
	config.Consumers = config.Consumers[:2]
	for i := range config.Consumers {
		target := &config.Consumers[i]
		target.GitHub, target.Branch = "example/"+target.Name, "main"
		target.Checks = []RequiredCheck{{Name: "consumer-contract", App: "fixture-ci"}}
	}
	provider := config.Provider.Repo
	strict := readFixtureFile(t, filepath.Join(provider, "openapi.yaml"))
	compatible := readFixtureFile(t, filepath.Join("..", "..", "examples", "migration", "openapi-compatible.yaml"))
	runGit(t, provider, "", "checkout", "--detach", original.Base)
	writeFixtureFile(t, filepath.Join(provider, "openapi.yaml"), compatible)
	runGit(t, provider, "", "commit", "-qam", "Accept both request fields")
	compat := runGit(t, provider, "", "rev-parse", "HEAD")
	writeFixtureFile(t, filepath.Join(provider, "openapi.yaml"), strict)
	runGit(t, provider, "", "commit", "-qam", "Retire compatibility fields")
	head := runGit(t, provider, "", "rev-parse", "HEAD")

	branches, tested := map[string]string{}, map[string]string{}
	branchCalls := map[string]int{}
	var drift string
	for _, c := range config.Consumers {
		branches[c.Name] = runGit(t, c.Repo, "", "rev-parse", "HEAD")
		tested[c.Name] = branches[c.Name]
	}
	var calls int
	g := newGitHub("test-token")
	g.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Fatal("missing GitHub authorization")
		}
		parts := strings.Split(r.URL.Path, "/")
		name := parts[3]
		switch {
		case strings.HasSuffix(r.URL.Path, "/git/ref/heads/main"):
			branchCalls[name]++
			revision := branches[name]
			if name == drift && branchCalls[name]%2 == 0 {
				revision = strings.Repeat("f", 40)
			}
			return jsonResponse(t, map[string]githubRef{"object": {SHA: revision}}), nil
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			revision := parts[5]
			if revision != branches[name] || r.URL.Query().Get("check_name") != "consumer-contract" {
				t.Fatalf("unexpected check request %s", r.URL)
			}
			return checkResponse(t, revision, tested[name]), nil
		default:
			t.Fatalf("unexpected GitHub request %s", r.URL)
			return nil, nil
		}
	})

	compatibleReport, err := checkRetirement(ctx, config, original.Base, compat, g)
	if err != nil || !compatibleReport.Ready || len(compatibleReport.Retirements) != 0 || calls != 0 {
		t.Fatalf("compatible addition must pass without querying consumers: %+v %v", compatibleReport, err)
	}
	scan, err := impact.Prepare(ctx, impact.Provider{
		Repo: provider, Base: compat, Head: head, Spec: "openapi.yaml",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	migrate := func(target Consumer, resolveManual bool) {
		t.Helper()
		target.Ref = branches[target.Name]
		report, err := scan.Scan(ctx, target.Consumer)
		if err != nil || !strings.Contains(report.Patch, "eventTypes") {
			t.Fatalf("explicit aliases must produce a patch: %+v %v", report, err)
		}
		runGit(t, target.Repo, report.Patch, "apply", "-")
		if resolveManual {
			// This fixture's unused raw request helper accepts arbitrary keys.
			client := filepath.Join(target.Repo, "client.go")
			body, _, ok := strings.Cut(readFixtureFile(t, client), "\nfunc RawSearchRequest(")
			if !ok {
				t.Fatal("missing ambiguous request fixture")
			}
			writeFixtureFile(t, client, body)
		}
		runGit(t, target.Repo, "", "commit", "-qam", "Migrate request body")
		branches[target.Name] = runGit(t, target.Repo, "", "rev-parse", "HEAD")
	}
	eventCLI, weekly := config.Consumers[0], config.Consumers[1]
	migrate(eventCLI, false)
	tested[eventCLI.Name] = branches[eventCLI.Name]

	red := runGate(t, config, compat, head, g)
	if red.Ready || len(red.Retirements) != 2 || len(red.Consumers[0].Blockers) != 0 ||
		!slices.Contains(red.Consumers[1].Blockers, "legacy_or_ambiguous_requests") {
		t.Fatalf("expected only weekly-report to block retirement: %+v", red)
	}
	migrate(weekly, true)
	pending := runGate(t, config, compat, head, g)
	if pending.Ready || !slices.Contains(pending.Consumers[1].Blockers, "required_checks_not_passed") ||
		pending.Consumers[1].Checks[0].Status != "missing" {
		t.Fatalf("old green CI must not count at the new head: %+v", pending)
	}
	tested[weekly.Name] = branches[weekly.Name]
	green := runGate(t, config, compat, head, g)
	if !green.Ready {
		t.Fatalf("both migrated clients with matching green CI should pass: %+v", green)
	}
	testClient(t, eventCLI.Repo, true)
	testClient(t, weekly.Repo, true)
	drift = weekly.Name
	branchCalls[weekly.Name] = 0
	moved := runGate(t, config, compat, head, g)
	if moved.Ready || !slices.Contains(moved.Consumers[1].Blockers, "branch_changed_during_check") {
		t.Fatalf("a moving downstream branch must block retirement: %+v", moved)
	}
}

func TestDraftChecksRequireApprovedHead(t *testing.T) {
	old, newHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	parent, tree := strings.Repeat("c", 40), strings.Repeat("d", 40)
	head, tested, base := old, "", parent
	var moveDuringLookup, moveBaseDuringLookup bool
	job := &Job{Target: &Consumer{GitHub: "demo/client", Branch: "main",
		Checks: []RequiredCheck{{Name: "consumer-contract", App: "fixture-ci"}}},
		DraftURL: "https://github.com/demo/client/pull/17", Revision: parent, Tree: tree, DraftRevision: old}
	g := newGitHub("test")
	g.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/pulls/17") {
			return jsonResponse(t, githubPull{State: "open", Draft: true, Head: githubRef{SHA: head}, Base: githubRef{Ref: "main", SHA: parent}}), nil
		}
		if r.URL.Path == "/repos/demo/client/git/ref/heads/main" {
			return jsonResponse(t, map[string]githubRef{"object": {SHA: base}}), nil
		}
		if r.URL.Path == "/repos/demo/client/git/commits/"+head {
			return jsonResponse(t, map[string]any{"tree": githubRef{SHA: tree}, "parents": []githubRef{{SHA: parent}}}), nil
		}
		if r.URL.Path == "/repos/demo/client/commits/"+head+"/check-runs" {
			response := checkResponse(t, head, tested)
			if moveDuringLookup {
				head = newHead
			}
			if moveBaseDuringLookup {
				base = newHead
			}
			return response, nil
		}
		return nil, fmt.Errorf("unexpected route %s", r.URL)
	})
	check := func(revision string, wantPassed bool) {
		t.Helper()
		evidence, err := g.draftValidation(t.Context(), job)
		if err != nil || evidence.Revision != revision || evidence.Passed != wantPassed {
			t.Fatalf("draft status: %+v %v", evidence, err)
		}
	}
	check(old, false)
	tested = old
	check(old, true)
	base = newHead
	if _, err := g.draftValidation(t.Context(), job); !errors.Is(err, errConflict) {
		t.Fatalf("old green check on an advanced base must not pass: %v", err)
	}
	base, moveBaseDuringLookup = parent, true
	if _, err := g.draftValidation(t.Context(), job); !errors.Is(err, errConflict) {
		t.Fatalf("base movement during CI lookup should return conflict: %v", err)
	}
	base, moveBaseDuringLookup = parent, false
	head = newHead
	tested = newHead
	if _, err := g.draftValidation(t.Context(), job); !errors.Is(err, errConflict) {
		t.Fatalf("unapproved green draft must not pass: %v", err)
	}
	head = old
	moveDuringLookup = true
	if _, err := g.draftValidation(t.Context(), job); !errors.Is(err, errConflict) {
		t.Fatalf("draft movement should return conflict: %v", err)
	}
}

func checkResponse(t *testing.T, revision, passing string) *http.Response {
	t.Helper()
	run := func(id int, sha, app string) map[string]any {
		return map[string]any{"id": id, "name": "consumer-contract", "head_sha": sha,
			"status": "completed", "conclusion": "success", "app": map[string]string{"slug": app}}
	}
	return jsonResponse(t, map[string]any{"total_count": 2, "check_runs": []any{
		run(1, passing, "fixture-ci"),
		run(2, revision, "unregistered-app"),
	}})
}

func jsonResponse(t *testing.T, value any) *http.Response {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}
}

func runGate(t *testing.T, config Config, base, head string, g *github) *GateReport {
	t.Helper()
	report, err := checkRetirement(context.Background(), config, base, head, g)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func readFixtureFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeFixtureFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}
