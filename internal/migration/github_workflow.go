package migration

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	workflowPageSize = 100
	maxWorkflowPages = 10
)

type workflowRun struct {
	ID         int64  `json:"id"`
	WorkflowID int64  `json:"workflow_id"`
	Attempt    int    `json:"run_attempt"`
	Head       string `json:"head_sha"`
	Status     string `json:"status"`
	Origin     struct {
		Name string `json:"full_name"`
	} `json:"head_repository"`
}

func (g *github) workflowChecks(ctx context.Context, repo, revision string, required []RequiredCheck) (map[RequiredCheck]CheckResult, error) {
	workflows := make(map[int64]map[string]RequiredCheck)
	results := make(map[RequiredCheck]CheckResult)
	for _, rule := range required {
		if !strings.EqualFold(rule.App, "github-actions") {
			continue
		}
		if rule.WorkflowID <= 0 {
			return nil, fmt.Errorf("required GitHub Actions check %q needs a workflow_id", rule.Name)
		}
		if workflows[rule.WorkflowID] == nil {
			workflows[rule.WorkflowID] = make(map[string]RequiredCheck)
		}
		workflows[rule.WorkflowID][rule.Name] = rule
		results[rule] = CheckResult{RequiredCheck: rule, Status: "missing"}
	}
	if len(workflows) == 0 {
		return results, nil
	}
	selected, err := g.latestWorkflowRuns(ctx, repo, revision, workflows)
	if err != nil {
		return nil, err
	}
	for id, run := range selected {
		rules := workflows[id]
		if run.Status != "completed" || run.Attempt < 1 {
			for _, rule := range rules {
				results[rule] = CheckResult{RequiredCheck: rule, Status: run.Status}
			}
			continue
		}
		if err := g.readWorkflowJobs(ctx, repo, revision, run, rules, results); err != nil {
			return nil, err
		}
	}
	if len(selected) == 0 {
		return results, nil
	}
	current, err := g.latestWorkflowRuns(ctx, repo, revision, workflows)
	if err != nil {
		return nil, err
	}
	if !maps.Equal(current, selected) {
		return nil, fmt.Errorf("configured workflow changed during the check: %w", errConflict)
	}
	return results, nil
}

func (g *github) latestWorkflowRuns(ctx context.Context, repo, revision string, workflows map[int64]map[string]RequiredCheck) (map[int64]workflowRun, error) {
	path := repo + "/actions/runs"
	if len(workflows) == 1 {
		for id := range workflows {
			path = repo + "/actions/workflows/" + strconv.FormatInt(id, 10) + "/runs"
		}
	}
	selected := make(map[int64]workflowRun)
	repository := strings.TrimPrefix(repo, "/repos/")
	for page := 1; page <= maxWorkflowPages; page++ {
		query := workflowPage(page)
		query.Set("head_sha", revision)
		query.Set("exclude_pull_requests", "true")
		var response struct {
			Total int           `json:"total_count"`
			Runs  []workflowRun `json:"workflow_runs"`
		}
		if err := g.call(ctx, http.MethodGet, path+"?"+query.Encode(), nil, &response); err != nil {
			return nil, err
		}
		for _, run := range response.Runs {
			if workflows[run.WorkflowID] != nil && run.ID > selected[run.WorkflowID].ID && run.Head == revision &&
				strings.EqualFold(run.Origin.Name, repository) {
				selected[run.WorkflowID] = run
			}
		}
		if response.Total <= page*workflowPageSize {
			return selected, nil
		}
		if len(response.Runs) != workflowPageSize {
			break
		}
	}
	return nil, fmt.Errorf("incomplete run history for configured workflows")
}

func (g *github) readWorkflowJobs(ctx context.Context, repo, revision string, run workflowRun, rules map[string]RequiredCheck, results map[RequiredCheck]CheckResult) error {
	path := fmt.Sprintf("%s/actions/runs/%d/attempts/%d/jobs", repo, run.ID, run.Attempt)
	for page := 1; page <= maxWorkflowPages; page++ {
		var response struct {
			Total int `json:"total_count"`
			Jobs  []struct {
				ID         int64  `json:"id"`
				Run        int64  `json:"run_id"`
				Name       string `json:"name"`
				Head       string `json:"head_sha"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				URL        string `json:"html_url"`
			} `json:"jobs"`
		}
		if err := g.call(ctx, http.MethodGet, path+"?"+workflowPage(page).Encode(), nil, &response); err != nil {
			return err
		}
		for _, job := range response.Jobs {
			rule, expected := rules[job.Name]
			if !expected {
				continue
			}
			if results[rule].ID != 0 || job.ID <= 0 || job.Run != run.ID || job.Head != revision {
				return fmt.Errorf("ambiguous or mismatched job %q in workflow %d", rule.Name, rule.WorkflowID)
			}
			results[rule] = CheckResult{RequiredCheck: rule, ID: job.ID, Status: job.Status, Conclusion: job.Conclusion, URL: job.URL}
		}
		if response.Total <= page*workflowPageSize {
			return nil
		}
		if len(response.Jobs) != workflowPageSize {
			break
		}
	}
	return fmt.Errorf("incomplete job list for workflow run %d", run.ID)
}

func workflowPage(page int) url.Values {
	return url.Values{"per_page": {strconv.Itoa(workflowPageSize)}, "page": {strconv.Itoa(page)}}
}
