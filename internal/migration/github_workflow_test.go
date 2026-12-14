package migration

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestRequiredActionsJobUsesConfiguredWorkflow(t *testing.T) {
	const repo = "/repos/demo/client"
	sha := strings.Repeat("a", 40)
	required := RequiredCheck{Name: "contract", App: "github-actions", WorkflowID: 7}
	g := newGitHub("test")
	run := workflowRun{ID: 20, WorkflowID: 7, Attempt: 2, Head: sha, Status: "completed"}
	run.Origin.Name = "demo/client"
	unrelated, fork := run, run
	unrelated.ID, unrelated.WorkflowID = 99, 8
	fork.ID, fork.Origin.Name = 98, "someone/client"
	jobConclusion, attempt := "failure", run.Attempt
	queries, listings, jobReads := 0, 0, 0
	g.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		queries++
		switch r.URL.Path {
		case repo + "/actions/workflows/7/runs":
			if r.URL.Query().Get("head_sha") != sha {
				t.Fatal("workflow runs were not scoped to the candidate commit")
			}
			listings++
			current := run
			if listings%2 == 0 {
				current.Attempt = attempt
			}
			return jsonResponse(t, map[string]any{"total_count": 3, "workflow_runs": []workflowRun{unrelated, fork, current}}), nil
		case repo + "/actions/runs/20/attempts/2/jobs":
			jobReads++
			return jsonResponse(t, map[string]any{"total_count": 2, "jobs": []map[string]any{
				{"id": 42, "run_id": 20, "head_sha": sha, "name": required.Name, "status": "completed", "conclusion": jobConclusion},
				{"id": 43, "run_id": 20, "head_sha": sha, "name": "lint", "status": "completed", "conclusion": "success"},
			}}), nil
		default:
			t.Fatalf("queried an untrusted check source: %s", r.URL.Path)
			return nil, errors.New("unexpected path")
		}
	})
	result, err := g.latestCheck(t.Context(), repo, sha, required)
	if err != nil || result.passed() || result.Conclusion != "failure" {
		t.Fatalf("another workflow overrode the configured one: %+v %v", result, err)
	}
	jobConclusion = "success"
	result, err = g.latestCheck(t.Context(), repo, sha, required)
	if err != nil || !result.passed() {
		t.Fatalf("approved workflow result not accepted: %+v %v", result, err)
	}
	beforeJobs := jobReads
	checks, err := g.requiredChecks(t.Context(), repo, sha, []RequiredCheck{required, {Name: "lint", App: "github-actions", WorkflowID: 7}})
	if err != nil || !allPassed(checks) || jobReads != beforeJobs+1 {
		t.Fatalf("checks from one workflow should share a lookup: %+v %v", checks, err)
	}
	attempt++
	if _, err := g.latestCheck(t.Context(), repo, sha, required); !errors.Is(err, errConflict) {
		t.Fatalf("workflow rerun invalidation did not take effect: %v", err)
	}
	required.WorkflowID = 0
	before := queries
	if _, err := g.latestCheck(t.Context(), repo, sha, required); err == nil || before != queries {
		t.Fatalf("unbound GitHub Actions check attempted to fall back: %v", err)
	}
}
