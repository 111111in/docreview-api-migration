package migration

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type CheckResult struct {
	RequiredCheck
	ID         int64  `json:"id,omitempty"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
	URL        string `json:"url,omitempty"`
}

func (c CheckResult) passed() bool { return c.Status == "completed" && c.Conclusion == "success" }

func (g *github) requiredChecks(ctx context.Context, repo, revision string, requirements []RequiredCheck) ([]CheckResult, error) {
	checks := make([]CheckResult, 0, len(requirements))
	workflows, err := g.workflowChecks(ctx, repo, revision, requirements)
	if err != nil {
		return checks, err
	}
	for _, required := range requirements {
		if check, ok := workflows[required]; ok {
			checks = append(checks, check)
			continue
		}
		check, err := g.latestCheck(ctx, repo, revision, required)
		if err != nil {
			return checks, err
		}
		checks = append(checks, check)
	}
	return checks, nil
}

func (g *github) latestCheck(ctx context.Context, repo, revision string, required RequiredCheck) (CheckResult, error) {
	if strings.EqualFold(required.App, "github-actions") {
		checks, err := g.workflowChecks(ctx, repo, revision, []RequiredCheck{required})
		return checks[required], err
	}
	result := CheckResult{RequiredCheck: required, Status: "missing"}
	const pageSize = 100
	for page := 1; page <= 10; page++ {
		query := url.Values{"check_name": {required.Name}, "filter": {"all"},
			"per_page": {strconv.Itoa(pageSize)}, "page": {strconv.Itoa(page)}}
		var response struct {
			Count int `json:"total_count"`
			Runs  []struct {
				ID         int64  `json:"id"`
				Name       string `json:"name"`
				Revision   string `json:"head_sha"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				URL        string `json:"html_url"`
				App        struct {
					Slug string `json:"slug"`
				} `json:"app"`
			} `json:"check_runs"`
		}
		route := repo + "/commits/" + revision + "/check-runs?" + query.Encode()
		if err := g.call(ctx, http.MethodGet, route, nil, &response); err != nil {
			return result, err
		}
		for _, run := range response.Runs {
			if run.ID > result.ID && run.Name == required.Name && run.App.Slug == required.App && run.Revision == revision {
				result.ID, result.Status, result.Conclusion, result.URL = run.ID, run.Status, run.Conclusion, run.URL
			}
		}
		if response.Count <= page*pageSize {
			return result, nil
		}
		if len(response.Runs) != pageSize {
			return result, fmt.Errorf("incomplete GitHub check history for %q", required.Name)
		}
	}
	return result, fmt.Errorf("GitHub check history exceeds pagination limit for %q", required.Name)
}

type DraftValidation struct {
	URL      string        `json:"draft_url"`
	State    string        `json:"state"`
	Draft    bool          `json:"draft"`
	Merged   bool          `json:"merged"`
	Revision string        `json:"revision"`
	Checks   []CheckResult `json:"checks"`
	Passed   bool          `json:"passed"`
}

func (g *github) draftValidation(ctx context.Context, j *Job) (DraftValidation, error) {
	var result DraftValidation
	if j.Target == nil || j.DraftURL == "" {
		return result, errNotFound
	}
	repo := "/repos/" + j.Target.GitHub
	address, err := url.Parse(j.DraftURL)
	if err != nil || address.Scheme != "https" || address.Host != "github.com" || address.User != nil {
		return result, fmt.Errorf("invalid URL for registered downstream draft")
	}
	path, id, _ := strings.Cut(address.Path, "/pull/")
	number, err := strconv.Atoi(id)
	if !strings.EqualFold(path, "/"+j.Target.GitHub) || err != nil || number <= 0 {
		return result, fmt.Errorf("invalid URL for registered downstream draft")
	}
	route := repo + "/pulls/" + strconv.Itoa(number)
	var first githubPull
	if err := g.call(ctx, http.MethodGet, route, nil, &first); err != nil {
		return result, err
	}
	if !shaPattern.MatchString(first.Head.SHA) || first.Base.Ref != j.Target.Branch {
		return result, fmt.Errorf("GitHub draft no longer matches its registered target: %w", errConflict)
	}
	if err := g.verifyDraftHead(ctx, repo, first.Head.SHA, j); err != nil {
		return result, err
	}
	if first.Merged {
		return DraftValidation{URL: j.DraftURL, State: first.State, Merged: true, Revision: first.Head.SHA}, nil
	}
	if first.State != "open" {
		return result, errConflict
	}
	if err := g.validateDraftBase(ctx, repo, j); err != nil {
		return result, err
	}
	checks, err := g.draftCheckRuns(ctx, repo, first.Head.SHA, j.Target.Checks)
	if err != nil {
		return result, err
	}
	var current githubPull
	if err := g.call(ctx, http.MethodGet, route, nil, &current); err != nil {
		return result, err
	}
	if current.Head.SHA != first.Head.SHA || current.Base.Ref != first.Base.Ref || current.Base.SHA != first.Base.SHA ||
		current.State != first.State || current.Merged != first.Merged {
		return result, errConflict
	}
	if err := g.validateDraftBase(ctx, repo, j); err != nil {
		return result, err
	}
	return DraftValidation{URL: j.DraftURL, State: current.State, Draft: current.Draft, Merged: current.Merged,
		Revision: first.Head.SHA, Checks: checks, Passed: allPassed(checks)}, nil
}

func (g *github) validateDraftBase(ctx context.Context, repo string, j *Job) error {
	revision, err := g.branchRevision(ctx, repo, j.Target.Branch)
	if err != nil {
		return err
	}
	if revision != j.Revision {
		return fmt.Errorf("downstream base has advanced since approval: %w", errConflict)
	}
	return nil
}
func allPassed(checks []CheckResult) bool {
	if len(checks) == 0 {
		return false
	}
	for _, check := range checks {
		if !check.passed() {
			return false
		}
	}
	return true
}
