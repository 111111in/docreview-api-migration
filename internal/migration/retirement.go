package migration

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
)

type RetirementState string

const (
	RetirementPending       RetirementState = "pending"
	RetirementBlocked       RetirementState = "blocked"
	RetirementReady         RetirementState = "ready"
	RetirementUnavailable   RetirementState = "unavailable"
	RetirementSuperseded    RetirementState = "superseded"
	RetirementNotApplicable RetirementState = "not_applicable"
	RetirementPaused        RetirementState = "paused"
)

type RetirementWatch struct {
	State        RetirementState         `json:"state"`
	Reason       string                  `json:"reason,omitempty"`
	CheckedAt    time.Time               `json:"checked_at,omitzero"`
	NextCheck    time.Time               `json:"next_check_at,omitzero"`
	ReportAt     time.Time               `json:"report_checked_at,omitzero"`
	Report       *GateReport             `json:"last_report,omitempty"`
	History      []RetirementObservation `json:"history"`
	Generation   uint64                  `json:"generation"`
	RecentEvents []string                `json:"recent_events,omitempty"`
}

type RetirementObservation struct {
	At        time.Time                    `json:"at"`
	State     RetirementState              `json:"state"`
	Reason    string                       `json:"reason,omitempty"`
	Consumers []RetirementConsumerEvidence `json:"consumers,omitempty"`
}

type RetirementConsumerEvidence struct {
	Name     string   `json:"name"`
	Revision string   `json:"revision,omitempty"`
	Blockers []string `json:"blockers,omitempty"`
}

func (w *RetirementWatch) observe(at time.Time, state RetirementState, reason string, report *GateReport) {
	w.State, w.Reason = state, reason
	event := RetirementObservation{At: at, State: state, Reason: reason}
	if report != nil {
		for _, c := range report.Consumers {
			event.Consumers = append(event.Consumers, RetirementConsumerEvidence{
				Name: c.Name, Revision: c.Revision, Blockers: slices.Clone(c.Blockers),
			})
		}
	}
	if n := len(w.History); n > 0 {
		previous := w.History[n-1]
		if previous.State == state && previous.Reason == reason && reflect.DeepEqual(previous.Consumers, event.Consumers) {
			return
		}
	}
	const historyLimit = 32
	w.History = append(w.History, event)
	if len(w.History) > historyLimit {
		w.History = slices.Clone(w.History[len(w.History)-historyLimit:])
	}
}

var errRetirementNotConfigured = errors.New("every downstream must have a GitHub branch and required checks")

func (m *Migration) retirementConfig() (Config, error) {
	c := Config{Provider: m.Provider}
	for _, job := range m.Jobs {
		if job.Target == nil {
			continue
		}
		if job.Target.GitHub == "" || len(job.Target.Checks) == 0 {
			return Config{}, errRetirementNotConfigured
		}
		c.Consumers = append(c.Consumers, *job.Target)
	}
	if len(c.Consumers) == 0 {
		return Config{}, errRetirementNotConfigured
	}
	return c, nil
}

func (s *Store) indexRetirement(m *Migration) {
	_, active := s.retirements[m.ID]
	if m.Retirement == nil || m.Retirement.NextCheck.IsZero() {
		delete(s.retirements, m.ID)
		if active {
			for _, j := range m.Jobs {
				if j.Target == nil || j.Target.GitHub == "" {
					continue
				}
				repo := strings.ToLower(j.Target.GitHub)
				delete(s.retirementRepos[repo], m.ID)
				if len(s.retirementRepos[repo]) == 0 {
					delete(s.retirementRepos, repo)
				}
			}
		}
		return
	}
	s.retirements[m.ID] = m.Retirement.NextCheck
	if !active {
		for _, j := range m.Jobs {
			if j.Target == nil || j.Target.GitHub == "" {
				continue
			}
			repo := strings.ToLower(j.Target.GitHub)
			if s.retirementRepos[repo] == nil {
				s.retirementRepos[repo] = make(map[string]struct{})
			}
			s.retirementRepos[repo][m.ID] = struct{}{}
		}
	}
}

func (s *Store) scheduleRetirement(id string, enable bool, now time.Time) (*RetirementWatch, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.read(id)
	if err != nil {
		return nil, err
	}
	if enable {
		if _, err := m.retirementConfig(); err != nil {
			return nil, err
		}
	}
	if m.Retirement == nil {
		if !enable {
			return nil, errNotFound
		}
		m.Retirement = new(RetirementWatch)
	}
	w := m.Retirement
	if !enable && w.State == RetirementPaused {
		return w, nil
	}
	if enable && w.State == RetirementPending {
		return w, nil
	}
	w.Generation++
	w.NextCheck = time.Time{}
	if enable {
		w.NextCheck = now
		w.observe(now, RetirementPending, "", nil)
	} else {
		w.observe(now, RetirementPaused, "", nil)
	}
	return w, s.save(m)
}

func (s *Store) nextRetirement(now time.Time) (*Migration, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var id string
	var next time.Time
	for key, due := range s.retirements {
		if _, running := s.inFlight[key]; running {
			continue
		}
		if next.IsZero() || due.Before(next) || due.Equal(next) && key < id {
			id, next = key, due
		}
	}
	if id == "" || next.After(now) {
		return nil, next, nil
	}
	m, err := s.read(id)
	if err == nil {
		s.inFlight[id] = m.Retirement.Generation
	}
	return m, next, err
}

type retirementResult struct {
	state  RetirementState
	reason string
	report *GateReport
}

func (s *Store) finishRetirement(m *Migration, result retirementResult, now time.Time, interval time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.releaseRetirement(m) {
		return nil
	}
	current, err := s.read(m.ID)
	if err != nil {
		return err
	}
	w := current.Retirement
	if w == nil || w.Generation != m.Retirement.Generation {
		return nil // A reviewer paused or requested a new evaluation.
	}
	w.CheckedAt = now
	w.NextCheck = now.Add(interval)
	switch result.state {
	case RetirementSuperseded, RetirementNotApplicable:
		w.NextCheck = time.Time{}
	case RetirementUnavailable:
		w.NextCheck = now.Add(2 * interval)
	}
	if result.report != nil {
		w.Report = result.report
		w.ReportAt = now
	}
	w.observe(now, result.state, result.reason, result.report)
	return s.save(current)
}

// releaseRetirement must be called with the store locked.
func (s *Store) releaseRetirement(m *Migration) bool {
	if generation, claimed := s.inFlight[m.ID]; !claimed || generation != m.Retirement.Generation {
		return false
	}
	delete(s.inFlight, m.ID)
	return true
}

func (w *Worker) evaluateRetirement(ctx context.Context, m *Migration) retirementResult {
	if w.github.token == "" {
		return retirementResult{state: RetirementUnavailable, reason: "github_token_missing"}
	}
	c, err := m.retirementConfig()
	if err != nil {
		return retirementResult{state: RetirementUnavailable, reason: "downstream_not_configured"}
	}
	checkCurrent := func() retirementResult {
		current, err := w.github.currentPull(ctx, m.Pull)
		if err != nil {
			slog.Warn("retirement pull request lookup failed", "migration", m.ID, "error", err)
			return retirementResult{state: RetirementUnavailable, reason: "upstream_pr_unavailable"}
		}
		if current.State != "open" || current.Head.SHA != m.Pull.Head || current.Base.SHA != m.Pull.Base {
			return retirementResult{state: RetirementSuperseded, reason: "upstream_pr_changed_or_closed"}
		}
		return retirementResult{}
	}
	if result := checkCurrent(); result.state != "" {
		return result
	}
	if _, _, err := providerSnapshots(ctx, m); err != nil {
		slog.Warn("retirement could not read provider snapshots", "migration", m.ID, "error", err)
		return retirementResult{state: RetirementUnavailable, reason: "upstream_snapshots_unavailable"}
	}
	report, err := checkRetirement(ctx, c, m.Pull.Base, m.Pull.Head, w.github)
	if err != nil {
		slog.Warn("retirement reevaluation failed", "migration", m.ID, "error", err)
		return retirementResult{state: RetirementUnavailable, reason: "evaluation_failed"}
	}
	if result := checkCurrent(); result.state != "" {
		return result
	}
	state := RetirementBlocked
	switch {
	case len(report.Retirements) == 0:
		state = RetirementNotApplicable
	case report.Ready:
		state = RetirementReady
	}
	return retirementResult{state: state, report: report}
}

func (w *Worker) SetRetirementInterval(interval time.Duration) error {
	if interval < 5*time.Second || interval > 24*time.Hour {
		return fmt.Errorf("retirement interval must be between 5s and 24h")
	}
	w.retirementInterval = interval
	return nil
}

func (w *Worker) SetRetirementWorkers(count int) error {
	if count < 1 || count > 16 {
		return fmt.Errorf("retirement workers must be between 1 and 16")
	}
	w.retirementWorkers = count
	return nil
}

func (w *Worker) runRetirements(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	var tasks sync.WaitGroup
	type completion struct {
		migration *Migration
		result    retirementResult
	}
	completed := make(chan completion, w.retirementWorkers)
	defer func() {
		cancel()
		tasks.Wait()
		close(completed)
		w.store.mu.Lock()
		defer w.store.mu.Unlock()
		for done := range completed {
			w.store.releaseRetirement(done.migration)
		}
	}()
	running := 0
	for ctx.Err() == nil {
		var next time.Time
		if running < w.retirementWorkers {
			m, due, err := w.store.nextRetirement(time.Now())
			if err != nil {
				return err
			}
			if m != nil {
				running++
				tasks.Go(func() {
					child, stop := context.WithTimeout(ctx, 3*time.Minute)
					defer stop()
					completed <- completion{m, w.evaluateRetirement(child, m)}
				})
				continue
			}
			next = due
		}
		var timer *time.Timer
		var tick <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(time.Until(next))
			tick = timer.C
		}
		var done completion
		select {
		case <-ctx.Done():
		case <-w.retirementWake:
		case <-tick:
		case done = <-completed:
		}
		if timer != nil {
			timer.Stop()
		}
		if done.migration != nil {
			running--
			if ctx.Err() != nil {
				w.store.mu.Lock()
				w.store.releaseRetirement(done.migration)
				w.store.mu.Unlock()
				return nil
			}
			if err := w.store.finishRetirement(done.migration, done.result, time.Now().UTC(), w.retirementInterval); err != nil {
				return err
			}
		}
	}
	return nil
}
