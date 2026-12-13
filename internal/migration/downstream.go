package migration

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

type downstreamSignal struct {
	repo   string
	branch string
	check  RequiredCheck
	id     string
}

func decodeDownstreamSignal(kind string, body []byte) (downstreamSignal, error) {
	var payload struct {
		Action     string
		Ref        string
		Before     string
		After      string
		Deleted    bool
		Repository struct {
			FullName string `json:"full_name"`
		}
		CheckRun struct {
			ID          int64
			Name        string
			Head        string `json:"head_sha"`
			Status      string
			Conclusion  string
			CompletedAt string `json:"completed_at"`
			App         struct{ Slug string }
			CheckSuite  struct {
				HeadBranch string `json:"head_branch"`
			} `json:"check_suite"`
		} `json:"check_run"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return downstreamSignal{}, err
	}
	signal := downstreamSignal{repo: strings.ToLower(payload.Repository.FullName)}
	if !validSlug(signal.repo) {
		return downstreamSignal{}, fmt.Errorf("repository.full_name is invalid")
	}
	var identity string
	switch kind {
	case "push":
		branch, ok := strings.CutPrefix(payload.Ref, "refs/heads/")
		if !ok || branch == "" || payload.Deleted {
			return downstreamSignal{}, nil
		}
		if !shaPattern.MatchString(payload.After) {
			return downstreamSignal{}, fmt.Errorf("push.after must be a full Git SHA")
		}
		signal.branch = branch
		identity = fmt.Sprintf("%s\x00%s\x00%s", branch, payload.Before, payload.After)
	case "check_run":
		check := payload.CheckRun
		if payload.Action != "completed" || check.Status != "completed" {
			return downstreamSignal{}, nil
		}
		if check.ID <= 0 || !shaPattern.MatchString(check.Head) || check.Name == "" || check.App.Slug == "" {
			return downstreamSignal{}, fmt.Errorf("completed check run identity is incomplete")
		}
		signal.branch = check.CheckSuite.HeadBranch
		signal.check = RequiredCheck{Name: check.Name, App: check.App.Slug}
		identity = fmt.Sprintf("%d\x00%s\x00%s\x00%s", check.ID, check.Head, check.CompletedAt, check.Conclusion)
	}
	sum := sha256.Sum256([]byte(kind + "\x00" + signal.repo + "\x00" + identity))
	signal.id = hex.EncodeToString(sum[:])
	return signal, nil
}

func (signal downstreamSignal) matches(c *Consumer) bool {
	return c != nil && strings.EqualFold(c.GitHub, signal.repo) &&
		(signal.branch == "" || signal.branch == c.Branch) &&
		(signal.check.Name == "" || slices.Contains(c.Checks, signal.check))
}

func (s *Store) signalRetirements(signal downstreamSignal, now time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	scheduled := 0
	for id := range s.retirementRepos[signal.repo] {
		m, err := s.read(id)
		if err != nil {
			return scheduled, err
		}
		active, running := s.inFlight[id]
		changed, wake := applyDownstreamSignal(m, signal, now, running && active == m.Retirement.Generation)
		if !changed {
			continue
		}
		if err := s.save(m); err != nil {
			return scheduled, err
		}
		if wake {
			scheduled++
		}
	}
	return scheduled, nil
}

func applyDownstreamSignal(m *Migration, signal downstreamSignal, now time.Time, running bool) (changed, wake bool) {
	w := m.Retirement
	if w == nil || w.NextCheck.IsZero() || slices.Contains(w.RecentEvents, signal.id) ||
		!slices.ContainsFunc(m.Jobs, func(j Job) bool { return signal.matches(j.Target) }) {
		return false, false
	}
	const receiptLimit = 64
	w.RecentEvents = append(w.RecentEvents, signal.id)
	if len(w.RecentEvents) > receiptLimit {
		w.RecentEvents = slices.Clone(w.RecentEvents[len(w.RecentEvents)-receiptLimit:])
	}
	wake = w.NextCheck.After(now) || running
	if wake {
		w.Generation++
		w.NextCheck = now
		w.observe(now, RetirementPending, "downstream_event", nil)
	}
	return true, wake
}
func (h handler) downstreamWebhook(w http.ResponseWriter, kind string, body []byte) {
	signal, err := decodeDownstreamSignal(kind, body)
	if err != nil {
		http.Error(w, "invalid downstream webhook payload", http.StatusBadRequest)
		return
	}
	if signal.id == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	scheduled, err := h.worker.store.signalRetirements(signal, time.Now().UTC())
	if scheduled > 0 {
		h.worker.notifyRetirements()
	}
	if err != nil {
		fail(w, err)
		return
	}
	if scheduled == 0 {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	sendJSON(w, http.StatusAccepted, map[string]int{"scheduled": scheduled})
}
