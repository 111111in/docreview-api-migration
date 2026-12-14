package migration

import (
	"context"
	"fmt"
	"log/slog"
	"slices"

	"docreview/internal/contract"
	"docreview/internal/impact"
	"docreview/internal/source"
)

type GateReport struct {
	Ready                bool              `json:"ready"`
	Provider             string            `json:"provider"`
	Spec                 string            `json:"spec"`
	Base                 string            `json:"merge_base"`
	Head                 string            `json:"head"`
	Retirements          []contract.Change `json:"retirements"`
	UnverifiedOperations []string          `json:"unverified_operations,omitempty"`
	Consumers            []GateConsumer    `json:"consumers"`
}

type GateConsumer struct {
	Name       string           `json:"name"`
	Repository string           `json:"repository,omitempty"`
	Branch     string           `json:"branch,omitempty"`
	Revision   string           `json:"revision,omitempty"`
	Requests   int              `json:"matched_retiring_requests"`
	Findings   []impact.Finding `json:"findings,omitempty"`
	Checks     []CheckResult    `json:"checks,omitempty"`
	Blockers   []string         `json:"blockers,omitempty"`
	Builds     []GateBuild      `json:"builds,omitempty"`
}

type GateBuild struct {
	Target            impact.BuildTarget `json:"target"`
	MissingOperations []string           `json:"missing_operations,omitempty"`
	Blockers          []string           `json:"blockers,omitempty"`
}

func CheckRetirement(ctx context.Context, config Config, base, head, githubToken string) (*GateReport, error) {
	return checkRetirement(ctx, config, base, head, newGitHub(githubToken))
}

func checkRetirement(ctx context.Context, config Config, base, head string, g *github) (*GateReport, error) {
	ctx = source.WithScanBudget(ctx)
	if err := config.validate(); err != nil {
		return nil, err
	}
	if !shaPattern.MatchString(base) || !shaPattern.MatchString(head) {
		return nil, fmt.Errorf("retirement gate requires full base and head Git SHAs")
	}
	scanner, err := impact.Prepare(ctx, impact.Provider{
		Repo: config.Provider.Repo, Base: base, Head: head, Spec: config.Provider.Spec,
	}, func(change contract.Change) bool {
		switch change.Kind {
		case contract.Removed, contract.Renamed, contract.PossibleRename:
			return true
		default:
			return false
		}
	})
	if err != nil {
		return nil, err
	}
	provider := scanner.Report
	report := &GateReport{Ready: true, Provider: config.Provider.GitHub, Spec: provider.Spec,
		Base: provider.Base, Head: provider.Head, Retirements: provider.Changes, Consumers: []GateConsumer{},
		UnverifiedOperations: provider.UnverifiedOperations}
	if len(report.UnverifiedOperations) > 0 {
		report.Ready = false
		return report, nil
	}
	if len(report.Retirements) == 0 {
		return report, nil
	}
	for _, target := range config.Consumers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result := g.gateConsumer(ctx, scanner, target)
		report.Consumers = append(report.Consumers, result)
	}
	for i := range report.Consumers {
		result := &report.Consumers[i]
		if len(result.Blockers) == 0 {
			repo := "/repos/" + result.Repository
			checks, err := g.requiredChecks(ctx, repo, result.Revision, config.Consumers[i].Checks)
			if err != nil || !allPassed(checks) || !slices.Equal(checks, result.Checks) {
				result.Blockers = append(result.Blockers, "checks_changed_during_gate")
			}
		}
	}
	for i := range report.Consumers {
		result := &report.Consumers[i]
		if len(result.Blockers) == 0 {
			repo := "/repos/" + result.Repository
			current, err := g.branchRevision(ctx, repo, result.Branch)
			switch {
			case err != nil:
				slog.Warn("retirement branch could not be confirmed", "consumer", result.Name, "error", err)
				result.Blockers = append(result.Blockers, "branch_revision_unavailable")
			case current != result.Revision:
				result.Blockers = append(result.Blockers, "branch_changed_during_check")
			}
		}
		report.Ready = report.Ready && len(result.Blockers) == 0
	}
	return report, nil
}

func (g *github) gateConsumer(ctx context.Context, scanner *impact.Scanner, target Consumer) GateConsumer {
	result := GateConsumer{Name: target.Name, Repository: target.GitHub, Branch: target.Branch}
	block := func(reason string, err error) GateConsumer {
		result.Blockers = append(result.Blockers, reason)
		if err != nil {
			slog.Warn("retirement evidence unavailable", "consumer", target.Name, "reason", reason, "error", err)
		}
		return result
	}
	if target.GitHub == "" || len(target.Checks) == 0 {
		return block("github_branch_and_required_checks_not_configured", nil)
	}
	if len(target.BuildTargets) == 0 {
		return block("go_build_targets_not_configured", nil)
	}
	repo := "/repos/" + target.GitHub
	revision, err := g.branchRevision(ctx, repo, target.Branch)
	if err != nil {
		return block("branch_revision_unavailable", err)
	}
	result.Revision = revision
	if target.Fetch {
		if _, err := source.OpenGit(ctx, target.Repo, revision); err != nil {
			remote := "https://github.com/" + target.GitHub + ".git"
			if err := fetchMirror(ctx, target.Repo, remote, revision); err != nil {
				return block("downstream_fetch_failed", err)
			}
		}
	}
	target.Ref = revision
	for _, build := range target.BuildTargets {
		consumer, err := scanner.ScanBuild(ctx, target.Consumer, build)
		if err != nil {
			return block("downstream_scan_failed", err)
		}
		result.Requests += consumer.ChangedRequests
		result.Findings = append(result.Findings, consumer.Findings...)
		coverage := GateBuild{Target: build}
		if len(consumer.Warnings) > 0 {
			slog.Warn("retirement scan is incomplete", "consumer", target.Name, "build", build, "warnings", consumer.Warnings)
			coverage.Blockers = append(coverage.Blockers, "scan_incomplete")
		}
		for _, change := range scanner.Report.Changes {
			if consumer.MatchedOperations[change.Operation] == 0 {
				coverage.MissingOperations = append(coverage.MissingOperations, change.Operation)
			}
		}
		coverage.MissingOperations = slices.Compact(coverage.MissingOperations)
		if len(coverage.MissingOperations) > 0 {
			coverage.Blockers = append(coverage.Blockers, "no_statically_identified_request_to_retiring_operations")
		}
		if len(consumer.Findings) > 0 {
			coverage.Blockers = append(coverage.Blockers, "legacy_or_ambiguous_requests")
		}
		for _, reason := range coverage.Blockers {
			if !slices.Contains(result.Blockers, reason) {
				result.Blockers = append(result.Blockers, reason)
			}
		}
		result.Builds = append(result.Builds, coverage)
	}
	result.Checks, err = g.requiredChecks(ctx, repo, revision, target.Checks)
	if err != nil {
		return block("checks_unavailable", err)
	}
	if !allPassed(result.Checks) {
		result.Blockers = append(result.Blockers, "required_checks_not_passed")
	}
	return result
}
