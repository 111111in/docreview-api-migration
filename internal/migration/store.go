package migration

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

type Status string

const (
	Queued        Status = "queued"
	Analyzing     Status = "analyzing"
	Failed        Status = "analysis_failed"
	Clean         Status = "clean"
	Manual        Status = "manual_review"
	Ready         Status = "awaiting_approval"
	Approved      Status = "approved"
	PublishQueued Status = "publish_queued"
	Publishing    Status = "publishing"
	PublishFailed Status = "publish_failed"
	Published     Status = "draft_opened"
	Stale         Status = "stale"
	Superseded    Status = "superseded"
)

type Pull struct {
	Repository    string `json:"repository"`
	Number        int    `json:"number"`
	Base          string `json:"base"`
	Head          string `json:"head"`
	PolicyVersion string `json:"policy_version,omitempty"`
}

func (p Pull) id() string {
	data := fmt.Sprintf("%s/%d/%s/%s", strings.ToLower(p.Repository), p.Number, p.Base, p.Head)
	if p.PolicyVersion != "" {
		data += "/" + p.PolicyVersion
	}
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:])
}

type Audit struct {
	Status Status    `json:"status"`
	At     time.Time `json:"at"`
	Note   string    `json:"note,omitempty"`
	Actor  string    `json:"actor,omitempty"`
}

type Job struct {
	Name            string          `json:"name"`
	Status          Status          `json:"status"`
	Revision        string          `json:"revision,omitempty"`
	Attempts        int             `json:"analysis_attempts"`
	PublishAttempts int             `json:"publish_attempts"`
	Error           string          `json:"error,omitempty"`
	Patch           string          `json:"patch,omitempty"`
	PatchSHA        string          `json:"patch_sha256,omitempty"`
	Tree            string          `json:"patched_tree,omitempty"`
	Report          json.RawMessage `json:"report,omitempty"`
	DraftURL        string          `json:"draft_url,omitempty"`
	DraftRevision   string          `json:"draft_revision,omitempty"`
	Audit           []Audit         `json:"audit"`
	Target          *Consumer       `json:"target,omitempty"`
	patchPresent    bool
	reportPresent   bool
	lease           string
}

type Migration struct {
	ID                string           `json:"id"`
	Pull              Pull             `json:"pull_request"`
	Provider          Provider         `json:"provider"`
	Created           time.Time        `json:"created_at"`
	Jobs              []Job            `json:"jobs"`
	Retirement        *RetirementWatch `json:"retirement,omitempty"`
	EvidenceExpiredAt time.Time        `json:"evidence_expired_at,omitzero"`
	retirementLease   string
}

func (j *Job) transition(status Status, note string) {
	j.Status = status
	j.Audit = append(j.Audit, Audit{Status: status, At: time.Now().UTC(), Note: note})
}

var (
	errNotFound  = errors.New("migration or job not found")
	errConflict  = errors.New("action does not match current job state")
	errLeaseLost = errors.New("task lease is no longer held")
)

// StateStore provides the same migration operations to the HTTP server and workers
// in both the local and shared deployment modes.
type StateStore interface {
	Close() error
	enqueue(Pull, Config, ...string) (string, bool, error)
	get(string) (*Migration, error)
	readScoped(context.Context, string, principal, snapshotRead, string) (*Migration, error)
	browse(context.Context, browseQuery) ([]migrationSummary, error)
	edit(string, string, func(*Job) error) error
	claim() (*Migration, *Job, error)
	editClaimed(string, *Job, func(*Job) error) error
	abandonJob(string, *Job) error
	scheduleRetirement(string, bool, time.Time, ...string) (*RetirementWatch, error)
	nextRetirement(time.Time) (*Migration, time.Time, error)
	finishRetirement(*Migration, retirementResult, time.Time, time.Duration) error
	abandonRetirement(*Migration) error
	signalRetirements(downstreamSignal, time.Time) (int, error)
	pruneEvidence(context.Context, time.Time, time.Time, int) (int, error)
	pollInterval() time.Duration
}

// Each migration is saved as one atomic replacement, including its audit and artifacts.
// An OS lock gives the directory a single writer and is released on process exit.
type Store struct {
	mu              sync.Mutex
	dir             string
	root            *os.Root
	lock            *os.File
	ids             []string
	newest          []browseCursor
	summaries       map[string]migrationSummary
	queue           []jobKey
	retirements     map[string]time.Time
	retirementRepos map[string]map[string]struct{}
	inFlight        map[string]uint64
	evidenceBytes   map[string]int64
	totalEvidence   int64
}

type jobKey struct{ id, name string }

func OpenStore(dir string) (*Store, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := prepareStateDirectory(dir); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	opened := false
	defer func() {
		if !opened {
			root.Close()
		}
	}()
	if err := verifyOpenedState(root, ".", true); err != nil {
		return nil, err
	}
	if _, err := root.Lstat(".lock"); err == nil {
		if err := verifyOpenedState(root, ".lock", false); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	lock, err := lockStateRoot(root)
	if err != nil {
		return nil, fmt.Errorf("open migration state lock: %w", err)
	}
	store := &Store{dir: dir, root: root, lock: lock, retirements: make(map[string]time.Time),
		summaries: make(map[string]migrationSummary), evidenceBytes: make(map[string]int64),
		retirementRepos: make(map[string]map[string]struct{}), inFlight: make(map[string]uint64)}
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		lock.Close()
		return nil, err
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if ok && idPattern.MatchString(id) {
			if err := verifyOpenedState(root, entry.Name(), false); err != nil {
				lock.Close()
				return nil, err
			}
			m, err := store.read(id)
			if err != nil {
				lock.Close()
				return nil, err
			}
			store.ids = append(store.ids, id)
			bytes, err := snapshotEvidenceBytes(m)
			if err != nil {
				lock.Close()
				return nil, err
			}
			store.evidenceBytes[id] = bytes
			store.totalEvidence += bytes
			store.summaries[id] = summarizeMigration(m)
			store.newest = append(store.newest, browseCursor{m.Created, id})
			store.indexRetirement(m)
			for _, job := range m.Jobs {
				switch job.Status {
				case Queued, Analyzing, PublishQueued, Publishing:
					store.queue = append(store.queue, jobKey{id, job.Name})
				}
			}
		}
	}
	slices.SortFunc(store.newest, newestFirst)
	opened = true
	return store, nil
}

func (s *Store) Close() error { return errors.Join(s.lock.Close(), s.root.Close()) }

func (s *Store) read(id string) (*Migration, error) {
	if !idPattern.MatchString(id) {
		return nil, errNotFound
	}
	file, err := s.root.Open(id + ".json")
	if errors.Is(err, os.ErrNotExist) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxSnapshotRead+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSnapshotRead {
		return nil, errSnapshotTooLarge
	}
	var m Migration
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("read migration %s: %w", id, err)
	}
	return &m, nil
}

func (s *Store) save(m *Migration) error {
	data, err := marshalSnapshot(m)
	if err != nil {
		return err
	}
	size, err := snapshotEvidenceBytes(m)
	if err != nil {
		return err
	}
	delta := size - s.evidenceBytes[m.ID]
	if delta > 0 && s.totalEvidence+delta > maxStoredEvidence {
		return errEvidenceStorageFull
	}
	name := ".migration-" + rand.Text()
	temp, err := s.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer s.root.Remove(name)
	_, writeErr := temp.Write(data)
	if writeErr == nil {
		writeErr = temp.Sync()
	}
	if err := errors.Join(writeErr, temp.Close()); err != nil {
		return err
	}
	if err := s.root.Rename(name, m.ID+".json"); err != nil {
		return err
	}
	s.summaries[m.ID] = summarizeMigration(m)
	s.evidenceBytes[m.ID] = size
	s.totalEvidence += delta
	s.indexRetirement(m)
	return nil
}

func (s *Store) enqueue(p Pull, c Config, actor ...string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := p.id()
	if _, err := s.read(id); !errors.Is(err, errNotFound) {
		return id, false, err
	}
	m := newMigration(p, c, actor...)
	if err := s.checkAdmission(&m); err != nil {
		return "", false, err
	}
	if err := s.save(&m); err != nil {
		return "", false, err
	}
	s.ids = append(s.ids, id)
	key := browseCursor{m.Created, m.ID}
	i, _ := slices.BinarySearchFunc(s.newest, key, newestFirst)
	s.newest = slices.Insert(s.newest, i, key)
	for _, job := range m.Jobs {
		s.queue = append(s.queue, jobKey{id, job.Name})
	}
	return id, true, nil
}

func newMigration(p Pull, c Config, actor ...string) Migration {
	m := Migration{ID: p.id(), Pull: p, Provider: c.Provider, Created: time.Now().UTC()}
	if len(c.Provider.Docs) > 0 {
		m.Jobs = append(m.Jobs, Job{Name: "provider-docs"})
	}
	for _, target := range c.Consumers {
		m.Jobs = append(m.Jobs, Job{Name: target.Name, Target: &target})
	}
	for i := range m.Jobs {
		m.Jobs[i].transition(Queued, "")
		if len(actor) > 0 {
			m.Jobs[i].Audit[0].Actor = actor[0]
		}
	}
	return m
}

func (s *Store) get(id string) (*Migration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.read(id)
}

func (m *Migration) job(name string) (*Job, error) {
	i := slices.IndexFunc(m.Jobs, func(j Job) bool { return j.Name == name })
	if i < 0 {
		return nil, errNotFound
	}
	return &m.Jobs[i], nil
}

func (s *Store) edit(id, name string, fn func(*Job) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.read(id)
	if err != nil {
		return err
	}
	job, err := m.job(name)
	if err != nil {
		return err
	}
	before := job.Status
	if err := fn(job); err != nil {
		return err
	}
	if !jobScheduled(before) && jobScheduled(job.Status) && s.pendingJobs(m.Pull.Repository) >= maxPending {
		return errAtCapacity
	}
	if err := s.save(m); err != nil {
		return err
	}
	if before != job.Status && jobQueued(job.Status) {
		s.queue = append(s.queue, jobKey{id, name})
	}
	return nil
}

func jobQueued(status Status) bool {
	return status == Queued || status == PublishQueued
}

func jobScheduled(status Status) bool {
	return jobQueued(status) || status == Analyzing || status == Publishing
}

func (s *Store) editClaimed(id string, job *Job, fn func(*Job) error) error {
	return s.edit(id, job.Name, fn)
}

func (s *Store) abandonJob(string, *Job) error { return nil }

func (s *Store) pollInterval() time.Duration { return 0 }

func (s *Store) claim() (*Migration, *Job, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return nil, nil, nil
	}
	key := s.queue[0]
	m, err := s.read(key.id)
	if err != nil {
		return nil, nil, err
	}
	job, err := m.job(key.name)
	if err != nil {
		return nil, nil, err
	}
	if err := startJob(job); err != nil {
		return nil, nil, err
	}
	if err := s.save(m); err != nil {
		return nil, nil, err
	}
	s.queue[0] = jobKey{}
	s.queue = s.queue[1:]
	return m, job, nil
}

func startJob(job *Job) error {
	switch job.Status {
	case Queued, Analyzing:
		job.Attempts++
		job.transition(Analyzing, "")
	case PublishQueued, Publishing:
		job.PublishAttempts++
		job.transition(Publishing, "")
	default:
		return fmt.Errorf("queued job %s has unexpected status %q", job.Name, job.Status)
	}
	job.Error = ""
	return nil
}
