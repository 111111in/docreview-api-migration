package migration

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"docreview/internal/review"
)

type policyPublisher struct{ calls int }

func (p *policyPublisher) draft(context.Context, *Migration, *Job) (string, error) {
	p.calls++
	return "https://github.com/example/client/pull/1", nil
}

func (p *policyPublisher) draftValidation(context.Context, *Job) (DraftValidation, error) {
	p.calls++
	return DraftValidation{}, nil
}

func TestRepositoryPolicyRevokesPendingWork(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pull, before := postgresFixture(1)
	oldID, _, err := store.enqueue(pull, before)
	if err != nil {
		t.Fatal(err)
	}
	old, err := store.get(oldID)
	if err != nil {
		t.Fatal(err)
	}
	after := before
	after.Consumers = append([]Consumer(nil), before.Consumers...)
	after.Consumers[0].GitHub = "example/replacement"
	changed := Registry{pull.Repository: after}
	for _, registry := range []Registry{{}, changed} {
		worker := NewWorker(store, review.Options{}, "token", registry)
		publisher := &policyPublisher{}
		worker.publisher = publisher
		job := old.Jobs[0]
		job.Status = Publishing
		if err := worker.process(t.Context(), old, &job); !errors.Is(err, errPolicyChanged) {
			t.Fatalf("outdated queue job was not blocked: %v", err)
		}
		if publisher.calls != 0 {
			t.Fatal("revoked job reached publisher")
		}
		if result := worker.evaluateRetirement(t.Context(), old); result.state != RetirementSuperseded || result.reason != "repository_policy_changed" {
			t.Fatalf("revoked retirement was not closed: %+v", result)
		}
	}
	worker := NewWorker(store, review.Options{}, "token", changed)
	api := NewAccessHandler(changed, worker, "webhook", LocalAccess("reviewer"))
	for _, path := range []string{"/migrations/" + oldID + "/evidence", "/migrations/" + oldID + "/jobs/client/report"} {
		if res := workspaceRequest(api, http.MethodGet, path, "", true); res.Code != http.StatusConflict {
			t.Fatalf("old policy exposed evidence: %d %s", res.Code, res.Body.String())
		}
	}
	h := handler{worker: worker}
	rebound, err := h.bindPolicy(pull, after)
	if err != nil || rebound.id() == oldID {
		t.Fatalf("same PR snapshot after a policy change needs a new identity: %v", err)
	}
	id, created, err := store.enqueue(rebound, after)
	if err != nil || !created || id != rebound.id() {
		t.Fatalf("could not enqueue updated policy: %q %t %v", id, created, err)
	}
	updated, err := store.get(id)
	if err != nil || worker.checkPolicy(updated) != nil {
		t.Fatalf("current policy cannot run: %v", err)
	}
	original := handler{worker: NewWorker(store, review.Options{}, "", Registry{pull.Repository: before})}
	if same, err := original.bindPolicy(pull, before); err != nil || same.id() != oldID {
		t.Fatalf("unchanged legacy snapshot lost its identity: %v", err)
	}
}

func TestStoredModelOnlyPatchCannotBeApproved(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pull, config := postgresFixture(3)
	config.Provider.Docs = []string{"README.md"}
	id, _, err := store.enqueue(pull, config)
	if err != nil {
		t.Fatal(err)
	}
	revision, hash := strings.Repeat("d", 40), strings.Repeat("a", 64)
	if err := store.edit(id, "provider-docs", func(job *Job) error {
		job.Patch = "stored-patch"
		job.Revision, job.PatchSHA, job.Tree = revision, hash, strings.Repeat("b", 40)
		job.Report = []byte(`{"findings":[{"matched_by":"model_tool"}]}`)
		job.transition(Ready, "")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	h := NewHandler(config, NewWorker(store, review.Options{}, ""), "secret", "reviewer")
	response := workspaceRequest(h, http.MethodPost, "/migrations/"+id+"/jobs/provider-docs/approve",
		`{"revision":"`+revision+`","patch_sha256":"`+hash+`"}`, true)
	if response.Code != http.StatusConflict {
		t.Fatalf("legacy model-only patch was accepted: %d %s", response.Code, response.Body.String())
	}
	response = workspaceRequest(h, http.MethodGet, "/migrations/"+id+"/jobs/provider-docs/patch", "", true)
	if response.Code != http.StatusConflict {
		t.Fatalf("legacy model-only patch was offered for download: %d", response.Code)
	}
}
