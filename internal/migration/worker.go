package migration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"docreview/internal/impact"
	"docreview/internal/review"
	"docreview/internal/source"
)

type publisher interface {
	draft(context.Context, *Migration, *Job) (string, error)
	draftValidation(context.Context, *Job) (DraftValidation, error)
}

type Worker struct {
	store              StateStore
	options            review.Options
	publisher          publisher
	github             *github
	registry           Registry
	retirementInterval time.Duration
	retirementWorkers  int
	evidenceRetention  time.Duration
	wake               chan struct{}
	retirementWake     chan struct{}
}

func (w *Worker) SetEvidenceRetention(retention time.Duration) error {
	if retention < 0 || retention > 0 && retention < 24*time.Hour {
		return fmt.Errorf("evidence retention must be zero or at least 24 hours")
	}
	w.evidenceRetention = retention
	return nil
}
func NewWorker(store StateStore, options review.Options, githubToken string, registry ...Registry) *Worker {
	g := newGitHub(githubToken)
	w := &Worker{store: store, options: options, github: g, retirementInterval: time.Minute, retirementWorkers: 2,
		wake: make(chan struct{}, 1), retirementWake: make(chan struct{}, 1)}
	if len(registry) > 0 {
		w.registry = registry[0]
	}
	if githubToken != "" {
		w.publisher = g
	}
	return w
}

func (w *Worker) notify() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

func (w *Worker) notifyRetirements() {
	select {
	case w.retirementWake <- struct{}{}:
	default:
	}
}

func (w *Worker) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	workerCount := 2
	if w.evidenceRetention > 0 {
		workerCount++
	}
	done := make(chan error, workerCount)
	go func() { done <- w.runJobs(ctx) }()
	go func() { done <- w.runRetirements(ctx) }()
	if w.evidenceRetention > 0 {
		go func() { done <- w.runRetention(ctx) }()
	}
	first := <-done
	cancel()
	for i := 1; i < workerCount; i++ {
		first = errors.Join(first, <-done)
	}
	return first
}

func (w *Worker) runJobs(ctx context.Context) error {
	for ctx.Err() == nil {
		m, j, err := w.store.claim()
		if err != nil {
			return err
		}
		if j == nil {
			waitForWork(ctx, w.wake, w.store.pollInterval())
			continue
		}
		jobCtx, cancel := context.WithTimeout(ctx, taskTimeout)
		err = w.process(jobCtx, m, j)
		cancel()
		if ctx.Err() != nil {
			return w.store.abandonJob(m.ID, j)
		}
		if errors.Is(err, errLeaseLost) {
			continue
		}
		if err != nil {
			failure := Failed
			if errors.Is(err, errPolicyChanged) {
				failure = Superseded
			} else if j.Status == Publishing {
				failure = PublishFailed
				switch {
				case errors.Is(err, errStale):
					failure = Stale
				case errors.Is(err, errSuperseded):
					failure = Superseded
				}
			}
			j.Error = err.Error()
			note := ""
			if errors.Is(err, errPolicyChanged) {
				note = errPolicyChanged.Error()
			}
			j.transition(failure, note)
			slog.Warn("migration job failed", "migration", m.ID, "job", j.Name, "status", failure, "error", err)
		}
		err = w.persistJobResult(m.ID, j)
		if err != nil {
			if errors.Is(err, errLeaseLost) {
				continue
			}
			return err
		}
		slog.Info("migration job finished", "migration", m.ID, "job", j.Name, "status", j.Status)
	}
	return nil
}

func (w *Worker) persistJobResult(id string, job *Job) error {
	err := w.store.editClaimed(id, job, func(stored *Job) error {
		*stored = *job
		return nil
	})
	if !permanentSnapshotError(err) {
		return err
	}
	slog.Warn("migration result rejected by storage", "migration", id, "job", job.Name, "error", err)
	var fallback Job
	if err := w.store.editClaimed(id, job, func(stored *Job) error {
		failure := Failed
		if stored.Status == Publishing {
			failure = PublishFailed
		}
		stored.Error = err.Error()
		stored.transition(failure, "result rejected by storage")
		fallback = *stored
		return nil
	}); err != nil {
		return err
	}
	*job = fallback
	return nil
}

func waitForWork(ctx context.Context, wake <-chan struct{}, poll time.Duration) {
	var tick <-chan time.Time
	if poll > 0 {
		timer := time.NewTimer(poll)
		defer timer.Stop()
		tick = timer.C
	}
	select {
	case <-ctx.Done():
	case <-wake:
	case <-tick:
	}
}

func (w *Worker) process(ctx context.Context, m *Migration, j *Job) error {
	if err := w.checkPolicy(m); err != nil {
		return err
	}
	if j.Status == Publishing {
		if w.publisher == nil {
			return fmt.Errorf("DOCREVIEW_GITHUB_TOKEN is required to publish this draft")
		}
		url, err := w.publisher.draft(ctx, m, j)
		if err != nil {
			return err
		}
		j.DraftURL = url
		j.transition(Published, url)
		return nil
	}
	return w.analyze(ctx, m, j)
}

func (w *Worker) analyze(ctx context.Context, m *Migration, j *Job) error {
	ctx = source.WithScanBudget(ctx)
	repo := m.Provider.Repo
	if j.Revision == "" {
		j.Revision = m.Pull.Head
		if j.Target != nil {
			repo = j.Target.Repo
			revision, err := consumerRevision(ctx, j.Target)
			if err != nil {
				j.Revision = ""
				return err
			}
			j.Revision = revision
		}
		if err := w.store.editClaimed(m.ID, j, func(stored *Job) error {
			stored.Revision = j.Revision
			return nil
		}); err != nil {
			return err
		}
	}
	base, head, err := providerSnapshots(ctx, m)
	if err != nil {
		return err
	}
	var manual bool
	var report any
	if j.Target == nil {
		before, err := base.MergeBase(head)
		if err != nil {
			return err
		}
		options := w.options
		options.Spec, options.DocRoots = m.Provider.Spec, m.Provider.Docs
		res, err := review.Run(ctx, before, head, options)
		if err != nil {
			return err
		}
		res.Base, res.Head = before.Revision(), head.Revision()
		j.Patch, report = res.Patch, res
		manual = res.Patched < len(res.Findings) || len(res.Warnings) > 0
	} else {
		repo = j.Target.Repo
		target := j.Target.Consumer
		target.Ref = j.Revision
		res, err := impact.Run(ctx, impact.Config{
			Provider:  impact.Provider{Repo: m.Provider.Repo, Base: base.Revision(), Head: head.Revision(), Spec: m.Provider.Spec},
			Consumers: []impact.Consumer{target},
		})
		if err != nil {
			return err
		}
		result := res.Consumers[0]
		j.Patch, report = result.Patch, res
		manual = len(res.UnverifiedOperations) > 0 || len(result.Warnings) > 0 || slices.ContainsFunc(result.Findings, func(f impact.Finding) bool {
			return f.Status != impact.PatchReady
		})
	}
	if len(j.Patch) > maxJobArtifact {
		j.Patch = ""
		return errSnapshotTooLarge
	}
	data, err := json.Marshal(report)
	if err != nil {
		return err
	}
	if len(data) > maxJobArtifact {
		j.Patch = ""
		return errSnapshotTooLarge
	}
	j.Report = data
	if j.Patch != "" {
		tree, err := verifyPatch(ctx, repo, j.Revision, j.Patch, false)
		if err != nil {
			return fmt.Errorf("verify migration patch: %w", err)
		}
		sum := sha256.Sum256([]byte(j.Patch))
		j.Tree, j.PatchSHA = tree.Head, hex.EncodeToString(sum[:])
	}
	switch {
	case manual:
		j.transition(Manual, "review outstanding findings")
	case j.Patch != "":
		j.transition(Ready, "patch applied to the pinned Git tree")
	default:
		j.transition(Clean, "")
	}
	return nil
}
