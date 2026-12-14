package replay

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"docreview/internal/document"
	"docreview/internal/model"
	"docreview/internal/review"
)

func TestDropboxRepairsMatchMaintainerExamples(t *testing.T) {
	suite, err := Load(filepath.Join("..", "..", "examples", "replay", "dropbox-sign-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := Run(t.Context(), suite, ".", []review.Options{{Mode: review.Links}})
	if err != nil {
		t.Fatal(err)
	}
	got := res.Modes[0]
	if res.Cases != 8 || got.TP != 4 || got.FP != 0 || got.FN != 0 ||
		got.CorrectRepairs != 4 || got.WrongRepairs != 0 || got.UnexpectedEdits != 0 {
		t.Fatalf("public documentation regression: %+v", got)
	}
}

func TestPublicRenamePreservesConsumerValues(t *testing.T) {
	suite, err := Load(filepath.Join("..", "..", "examples", "replay", "svix-contract-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(suite.Cases, func(c Case) bool { return c.ID == "svix-2749-linked-rename" })
	if i < 0 {
		t.Fatal("public rename fixture is missing")
	}
	report, err := runCase(t.Context(), suite.Cases[i], ".", review.Options{Mode: review.Links})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Findings) != 1 || report.Patched != 1 {
		t.Fatalf("expected one verified rename patch, got %+v", report)
	}
	const expected = "\n+{\"eventTypes\":[\"invoice.paid\"],\"limit\":10,\"withContent\":true}\n"
	if !strings.Contains(report.Patch, expected) {
		t.Fatalf("the patch didn't retain both request options:\n%s", report.Patch)
	}
}

func TestReplayScoresBodyMismatchAsWrongRepair(t *testing.T) {
	suite, err := Load(filepath.Join("..", "..", "examples", "replay", "svix-contract-cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range suite.Cases {
		if entry.ID != "svix-2749-explicit-rename" {
			continue
		}
		if entry.Expected[0].ExpectedBody == nil {
			t.Fatal("expected repaired body has not been annotated")
		}
		report, err := runCase(t.Context(), entry, ".", review.Options{Mode: review.Links})
		if err != nil {
			t.Fatal(err)
		}
		var correct, incorrect Metrics
		correct.record(entry, report, 0)
		entry.Expected[0].ExpectedBody["withContent"] = false
		incorrect.record(entry, report, 0)
		if correct.CorrectRepairs != 1 || incorrect.TP != 1 || incorrect.CorrectRepairs != 0 || incorrect.WrongRepairs != 1 {
			t.Fatalf("unexpected mismatch score: correct=%+v, incorrect=%+v", correct, incorrect)
		}
		return
	}
	t.Fatal("explicit rename replay case is missing")
}

func TestLinkedExamplesUseAnchorsAndAbstainOnConflicts(t *testing.T) {
	suite, err := Load(filepath.Join("..", "..", "examples", "replay", "cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	suite.Cases = slices.DeleteFunc(suite.Cases, func(c Case) bool { return !strings.HasPrefix(c.ID, "linked-") })
	if len(suite.Cases) != 9 {
		t.Fatalf("expected nine linked-document cases, found %d", len(suite.Cases))
	}
	result, err := Run(t.Context(), suite, ".", []review.Options{{Mode: review.Context}, {Mode: review.Links}})
	if err != nil {
		t.Fatal(err)
	}
	before, after := result.Modes[0], result.Modes[1]
	if before.TP != 0 || before.FN != 5 || after.TP != 5 || after.FN != 0 || after.FP != 0 || after.CorrectRepairs != 5 {
		t.Fatalf("unexpected comparison: before %+v, after %+v", before, after)
	}
	for _, c := range suite.Cases {
		if c.ID != "linked-two-hops" && c.ID != "linked-conflict" {
			continue
		}
		report, err := runCase(t.Context(), c, ".", review.Options{Mode: review.Links})
		if err != nil {
			t.Fatal(err)
		}
		trace := report.Trace[0]
		switch c.ID {
		case "linked-two-hops":
			if len(trace.References) != 1 || len(trace.References[0].Hops) != 2 ||
				trace.References[0].File != "api/contract.md" || trace.References[0].Line != 3 {
				t.Fatalf("expected verifiable two-hop evidence, got %+v", trace)
			}
		case "linked-conflict":
			if len(trace.References) != 2 || trace.Outcome != "conflicting_references" || report.Patch != "" {
				t.Fatalf("expected an auditable abstention, got %+v", report)
			}
		}
	}
}

type resolveFunc func(context.Context, model.Input) (model.Decision, error)

func (fn resolveFunc) Resolve(ctx context.Context, in model.Input) (model.Decision, error) {
	return fn(ctx, in)
}

func TestAmbiguousCaseReachesModelAndRequiresReview(t *testing.T) {
	suite, err := Load(filepath.Join("..", "..", "examples", "replay", "cases.json"))
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(suite.Cases, func(c Case) bool { return c.ID == "semantic-ambiguity" })
	if i < 0 {
		t.Fatal("ambiguous fixture is missing")
	}
	suite.Cases = []Case{suite.Cases[i]}
	resolver := resolveFunc(func(_ context.Context, input model.Input) (model.Decision, error) {
		for _, expected := range []string{"POST /cards/commute", "POST /cards/parking"} {
			if !slices.ContainsFunc(input.Candidates, func(item document.Candidate) bool { return item.Key == expected }) {
				t.Fatalf("candidate %q missing from %+v", expected, input.Candidates)
			}
		}
		return model.Decision{
			Operation: "POST /cards/commute", Evidence: "Public transit card",
			Requests: 2, Tools: []string{"read_operation(POST /cards/commute)"},
		}, nil
	})
	result, err := Run(t.Context(), suite, ".", []review.Options{
		{Mode: review.Context}, {Mode: review.Model, ModelMax: 1, Resolver: resolver},
	})
	if err != nil {
		t.Fatal(err)
	}
	local, simulated := result.Modes[0], result.Modes[1]
	if local.FN != 1 || simulated.TP != 1 || simulated.CorrectRepairs != 0 ||
		simulated.WrongRepairs != 0 || simulated.UnexpectedEdits != 0 || simulated.ModelRequests != 2 ||
		len(simulated.Details) != 1 || len(simulated.Details[0].MissedRepairs) != 1 || len(simulated.Details[0].Warnings) != 1 {
		t.Fatalf("unexpected replay metrics: %+v", result.Modes)
	}
}
