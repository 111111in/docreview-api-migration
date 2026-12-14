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
	m, err := h.migration(r)
	if err != nil {
		fail(w, err)
		return
	}
	if err := h.worker.checkPolicy(m); err != nil {
		fail(w, err)
		return
	}
	for i := range m.Jobs {
		job := &m.Jobs[i]
		if modelReviewRequired(job) {
			job.Patch = ""
		}
		if !namePattern.MatchString(job.Name) || job.Patch != "" && job.Tree != "" &&
			fmt.Sprintf("%x", sha256.Sum256([]byte(job.Patch))) != job.PatchSHA {
			fail(w, errors.New("invalid stored evidence for job "+job.Name))
			return
		}
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=docreview-"+m.ID+".zip")
	if err := writeEvidence(w, m); err != nil {
		slog.Warn("write migration evidence archive", "migration", m.ID, "error", err)
	}
}

func writeEvidence(w io.Writer, m *Migration) (err error) {
	archive := zip.NewWriter(w)
	defer func() { err = errors.Join(err, archive.Close()) }()
	write := func(path string, data []byte) (*evidenceFile, error) {
		entry, err := archive.Create(path)
		if err != nil {
			return nil, err
		}
		if _, err := entry.Write(data); err != nil {
			return nil, err
		}
		return &evidenceFile{Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}, nil
	}
	manifest := evidenceManifest{Version: 1, ID: m.ID, Pull: m.Pull, Created: m.Created, Exported: time.Now().UTC(),
		EvidenceExpiredAt: m.EvidenceExpiredAt, Jobs: make([]evidenceJob, 0, len(m.Jobs))}
	for _, job := range m.Jobs {
		evidence := evidenceJob{Name: job.Name, Status: job.Status, Revision: job.Revision, Tree: job.Tree, PatchSHA: job.PatchSHA,
			Draft: job.DraftURL, DraftRevision: job.DraftRevision, Audit: job.Audit}
		prefix := "jobs/" + job.Name + "/"
		if len(job.Report) > 0 {
			evidence.Report, err = write(prefix+"report.json", job.Report)
			if err != nil {
				return err
			}
		}
		if job.Patch != "" && job.Tree != "" {
			evidence.Patch, err = write(prefix+"change.patch", []byte(job.Patch))
			if err != nil {
				return err
			}
		}
		manifest.Jobs = append(manifest.Jobs, evidence)
	}
	if m.Retirement != nil {
		retirement := *m.Retirement
		retirement.RecentEvents = nil
		data, err := json.MarshalIndent(retirement, "", "  ")
		if err != nil {
			return err
		}
		manifest.Retirement, err = write("retirement.json", data)
		if err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	_, err = write("manifest.json", data)
	return err
}
