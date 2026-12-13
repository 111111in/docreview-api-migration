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
)

type publisher interface {
	draft(context.Context, *Migration, *Job) (string, error)
	draftValidation(context.Context, *Job) (DraftValidation, error)
}

type Worker struct {
	store              *Store
	options            review.Options
	publisher          publisher
	github             *github
	retirementInterval time.Duration
	wake               chan struct{}
}

func NewWorker(store *Store, options review.Options, githubToken string) *Worker {
	g := newGitHub(githubToken)
	w := &Worker{store: store, options: options, github: g, retirementInterval: time.Minute, wake: make(chan struct{}, 1)}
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

func (w *Worker) Run(ctx context.Context) error {
	for ctx.Err() == nil {
		tracked, next, err := w.store.nextRetirement(time.Now())
		if err != nil {
			return err
		}
		if tracked != nil {
			checkCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			result := w.evaluateRetirement(checkCtx, tracked)
			cancel()
			if ctx.Err() != nil {
				return nil
			}
			if err := w.store.finishRetirement(tracked, result, time.Now().UTC(), w.retirementInterval); err != nil {
				return err
			}
		}
		m, j, err := w.store.claim()
		if err != nil {
			return err
		}
		if j == nil {
			if tracked != nil {
				continue
			}
			var timer *time.Timer
			var tick <-chan time.Time
			if !next.IsZero() {
				timer = time.NewTimer(time.Until(next))
				tick = timer.C
			}
			select {
			case <-ctx.Done():
			case <-w.wake:
			case <-tick:
			}
			if timer != nil {
				timer.Stop()
			}
			continue
		}
		jobCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		err = w.process(jobCtx, m, j)
		cancel()
		if ctx.Err() != nil {
			return nil // The last persisted running state is recovered on restart.
		}
		if err != nil {
			failure := Failed
			if j.Status == Publishing {
				failure = PublishFailed
				switch {
				case errors.Is(err, errStale):
					failure = Stale
				case errors.Is(err, errSuperseded):
					failure = Superseded
				}
			}
			j.Error = err.Error()
			j.transition(failure, "")
			slog.Warn("migration job failed", "migration", m.ID, "job", j.Name, "status", failure, "error", err)
		}
		if err := w.store.edit(m.ID, j.Name, func(stored *Job) error {
			*stored = *j
			return nil
		}); err != nil {
			return err
		}
		slog.Info("migration job finished", "migration", m.ID, "job", j.Name, "status", j.Status)
	}
	return nil
}

func (w *Worker) process(ctx context.Context, m *Migration, j *Job) error {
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
		if err := w.store.edit(m.ID, j.Name, func(stored *Job) error {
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
		manual = len(result.Warnings) > 0 || slices.ContainsFunc(result.Findings, func(f impact.Finding) bool {
			return f.Status != impact.PatchReady
		})
	}
	j.Report, err = json.Marshal(report)
	if err != nil {
		return err
	}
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
