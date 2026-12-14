package migration

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
)

func (h handler) intake(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Repository string `json:"repository"`
		Number     int    `json:"number"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&input) != nil || decoder.Decode(new(any)) != io.EOF || input.Number <= 0 {
		http.Error(w, "expected a repository and a positive PR number", http.StatusBadRequest)
		return
	}
	config, registered := h.registry[strings.ToLower(strings.TrimSpace(input.Repository))]
	if !registered || !caller(r).permits(config.Provider.GitHub) {
		http.Error(w, "upstream repository is not registered", http.StatusNotFound)
		return
	}
	if h.worker.github.token == "" {
		http.Error(w, "manual intake needs DOCREVIEW_GITHUB_TOKEN", http.StatusServiceUnavailable)
		return
	}
	pull := Pull{Repository: config.Provider.GitHub, Number: input.Number}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	current, err := h.worker.github.currentPull(context.WithValue(ctx, operatorKey{}, caller(r).name), pull)
	switch {
	case errors.Is(err, errLookupLimited):
		fail(w, err)
	case hasStatus(err, http.StatusNotFound):
		http.Error(w, "GitHub PR is missing or inaccessible", http.StatusNotFound)
	case err != nil:
		slog.Warn("manual PR intake failed", "repository", pull.Repository, "number", pull.Number, "error", err)
		http.Error(w, "could not read the upstream PR from GitHub", http.StatusBadGateway)
	case current.State != "open":
		http.Error(w, "upstream PR is not open", http.StatusConflict)
	case !shaPattern.MatchString(current.Base.SHA) || !shaPattern.MatchString(current.Head.SHA):
		http.Error(w, "GitHub did not return full PR revisions", http.StatusBadGateway)
	default:
		pull.Base, pull.Head = current.Base.SHA, current.Head.SHA
		h.enqueue(w, pull, config, caller(r).name)
	}
}

type evidenceFile struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

type evidenceJob struct {
	Name          string        `json:"name"`
	Status        Status        `json:"status"`
	Revision      string        `json:"revision,omitempty"`
	Tree          string        `json:"patched_tree,omitempty"`
	PatchSHA      string        `json:"patch_sha256,omitempty"`
	Draft         string        `json:"draft_url,omitempty"`
	DraftRevision string        `json:"draft_revision,omitempty"`
	Audit         []Audit       `json:"audit"`
	Patch         *evidenceFile `json:"patch,omitempty"`
	Report        *evidenceFile `json:"report,omitempty"`
}

type evidenceManifest struct {
	Version           int           `json:"version"`
	ID                string        `json:"migration_id"`
	Pull              Pull          `json:"pull_request"`
	Created           time.Time     `json:"created_at"`
	Exported          time.Time     `json:"exported_at"`
	EvidenceExpiredAt time.Time     `json:"evidence_expired_at,omitzero"`
	Jobs              []evidenceJob `json:"jobs"`
	Retirement        *evidenceFile `json:"retirement,omitempty"`
}

func (h handler) exportEvidence(w http.ResponseWriter, r *http.Request) {
	actor := caller(r).name
	if !h.exportBudget.acquire(w, actor, time.Now()) {
		return
	}
	defer h.exportBudget.release(actor)
	m, err := h.migration(r, readEvidence)
	if err != nil {
		fail(w, err)
		return
	}
	if err := h.worker.checkPolicy(m); err != nil {
		fail(w, err)
		return
	}
	const maxEvidenceBytes = 32 << 20
	entries, err := prepareEvidence(r.Context(), m, maxEvidenceBytes)
	if errors.Is(err, errEvidenceTooLarge) {
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		if r.Context().Err() == nil {
			fail(w, err)
		}
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=docreview-"+m.ID+".zip")
	if err := writeEvidence(r.Context(), w, entries); err != nil && r.Context().Err() == nil {
		slog.Warn("write migration evidence archive", "migration", m.ID, "error", err)
	}
}

var errEvidenceTooLarge = errors.New("evidence archive exceeds the uncompressed size limit")

type evidenceEntry struct {
	path string
	data []byte
}

func prepareEvidence(ctx context.Context, m *Migration, remaining int) ([]evidenceEntry, error) {
	var entries []evidenceEntry
	add := func(path string, data []byte) (*evidenceFile, error) {
		if len(data) > remaining {
			return nil, errEvidenceTooLarge
		}
		remaining -= len(data)
		entries = append(entries, evidenceEntry{path, data})
		return &evidenceFile{Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}, nil
	}
	manifest := evidenceManifest{Version: 1, ID: m.ID, Pull: m.Pull, Created: m.Created, Exported: time.Now().UTC(),
		EvidenceExpiredAt: m.EvidenceExpiredAt, Jobs: make([]evidenceJob, 0, len(m.Jobs))}
	for i := range m.Jobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		job := &m.Jobs[i]
		if !namePattern.MatchString(job.Name) {
			return nil, errors.New("invalid stored evidence job name")
		}
		evidence := evidenceJob{Name: job.Name, Status: job.Status, Revision: job.Revision, Tree: job.Tree, PatchSHA: job.PatchSHA,
			Draft: job.DraftURL, DraftRevision: job.DraftRevision, Audit: job.Audit}
		prefix := "jobs/" + job.Name + "/"
		var err error
		if len(job.Report) > 0 {
			evidence.Report, err = add(prefix+"report.json", job.Report)
			if err != nil {
				return nil, err
			}
		}
		if job.Patch != "" && job.Tree != "" && !modelReviewRequired(job) {
			if len(job.Patch) > remaining {
				return nil, errEvidenceTooLarge
			}
			evidence.Patch, err = add(prefix+"change.patch", []byte(job.Patch))
			if err != nil {
				return nil, err
			}
			if evidence.Patch.SHA256 != job.PatchSHA {
				return nil, errors.New("invalid stored evidence patch hash for job " + job.Name)
			}
		}
		manifest.Jobs = append(manifest.Jobs, evidence)
	}
	if m.Retirement != nil {
		retirement := *m.Retirement
		retirement.RecentEvents = nil
		data, err := json.MarshalIndent(retirement, "", "  ")
		if err != nil {
			return nil, err
		}
		manifest.Retirement, err = add("retirement.json", data)
		if err != nil {
			return nil, err
		}
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, err
	}
	if len(data) > remaining {
		return nil, errEvidenceTooLarge
	}
	return append(entries, evidenceEntry{"manifest.json", data}), nil
}

func writeEvidence(ctx context.Context, w io.Writer, entries []evidenceEntry) error {
	archive := zip.NewWriter(w)
	for _, file := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		entry, err := archive.Create(file.path)
		if err != nil {
			return err
		}
		for chunk := range slices.Chunk(file.data, 32<<10) {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, err := entry.Write(chunk); err != nil {
				return err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return archive.Close()
}
