package migration

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/lib/pq"
)

type snapshotRead string

const (
	readMetadata   snapshotRead = "metadata"
	readPolicy     snapshotRead = "policy"
	readRetirement snapshotRead = "retirement"
	readReport     snapshotRead = "report"
	readPatch      snapshotRead = "patch"
	readEvidence   snapshotRead = "evidence"
)

const maxSnapshotRead = 32 << 20

var errSnapshotTooLarge = errors.New("migration exceeds the snapshot read limit")

type readJob struct {
	Job
	PatchData     json.RawMessage `json:"patch"`
	ReportData    json.RawMessage `json:"report"`
	AuditData     json.RawMessage `json:"audit"`
	PatchPresent  bool            `json:"_patch_present"`
	ReportPresent bool            `json:"_report_present"`
}

func decodeSnapshotRead(ctx context.Context, data []byte, view snapshotRead, selected string) (*Migration, error) {
	var record struct {
		Migration
		Jobs           []json.RawMessage `json:"jobs"`
		RetirementData json.RawMessage   `json:"retirement"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, fmt.Errorf("decode migration metadata: %w", err)
	}
	for _, raw := range record.Jobs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var fields readJob
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, err
		}
		job := fields.Job
		job.patchPresent = fields.PatchPresent || (len(fields.PatchData) > 0 && !bytes.Equal(fields.PatchData, []byte(`""`)) && !bytes.Equal(fields.PatchData, []byte(`null`)))
		job.reportPresent = fields.ReportPresent || len(fields.ReportData) > 0 && !bytes.Equal(fields.ReportData, []byte(`null`))
		if (view == readEvidence || view == readPatch && job.Name == selected) && len(fields.PatchData) > 0 {
			if err := json.Unmarshal(fields.PatchData, &job.Patch); err != nil {
				return nil, err
			}
		}
		if view == readEvidence || view == readReport && job.Name == selected ||
			job.Target == nil && job.patchPresent && (view == readMetadata || view == readPatch && job.Name == selected) {
			job.Report = fields.ReportData
		}
		if (view == readEvidence || view == readMetadata) && len(fields.AuditData) > 0 {
			if err := json.Unmarshal(fields.AuditData, &job.Audit); err != nil {
				return nil, err
			}
		}
		record.Migration.Jobs = append(record.Migration.Jobs, job)
	}
	if (view == readRetirement || view == readEvidence) && len(record.RetirementData) > 0 {
		if err := json.Unmarshal(record.RetirementData, &record.Migration.Retirement); err != nil {
			return nil, err
		}
	}
	return &record.Migration, ctx.Err()
}

func (s *Store) readScoped(ctx context.Context, id string, identity principal, view snapshotRead, job string) (*Migration, error) {
	s.mu.Lock()
	data, err := s.readScopedFile(ctx, id, identity)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return decodeSnapshotRead(ctx, data, view, job)
}

// The store lock covers file access so replacing a snapshot works on Windows.
func (s *Store) readScopedFile(ctx context.Context, id string, identity principal) ([]byte, error) {
	summary, exists := s.summaries[id]
	if !exists || !identity.permits(summary.Pull.Repository) {
		return nil, errNotFound
	}
	file, err := os.Open(filepath.Join(s.dir, id+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if info, err := file.Stat(); err != nil {
		return nil, err
	} else if info.Size() > maxSnapshotRead {
		return nil, errSnapshotTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSnapshotRead+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSnapshotRead {
		return nil, errSnapshotTooLarge
	}
	return data, nil
}

func (s *PostgresStore) readScoped(ctx context.Context, id string, identity principal, view snapshotRead, job string) (*Migration, error) {
	if identity.name == "" || !idPattern.MatchString(id) {
		return nil, errNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	// Authorize before inspecting JSON, then return the requested artifact and
	// policy metadata. Provider documentation needs its report for model review.
	var data []byte
	err := s.db.QueryRowContext(ctx, `WITH authorized AS MATERIALIZED (
		SELECT document FROM docreview_migrations
		WHERE id = $1 AND ($2::text[] IS NULL OR provider = ANY($2))
	), projected AS MATERIALIZED (
		SELECT (document - 'jobs' - 'retirement') ||
			CASE WHEN $3 IN ('retirement', 'evidence') AND document ? 'retirement'
				THEN jsonb_build_object('retirement', document->'retirement') ELSE '{}'::jsonb END ||
			jsonb_build_object('jobs', (SELECT coalesce(jsonb_agg((entry - 'patch' - 'report' - 'audit') ||
				jsonb_build_object('_patch_present', coalesce(entry->>'patch', '') <> '', '_report_present', entry->>'report' IS NOT NULL) ||
				CASE WHEN $3 IN ('metadata', 'evidence') AND entry ? 'audit'
					THEN jsonb_build_object('audit', entry->'audit') ELSE '{}'::jsonb END ||
				CASE WHEN ($3 = 'evidence' OR $3 = 'patch' AND entry->>'name' = $4) AND entry ? 'patch'
					THEN jsonb_build_object('patch', entry->'patch') ELSE '{}'::jsonb END ||
				CASE WHEN entry ? 'report' AND ($3 = 'evidence' OR $3 = 'report' AND entry->>'name' = $4 OR
					(($3 = 'metadata' OR $3 = 'patch' AND entry->>'name' = $4) AND entry->>'target' IS NULL AND coalesce(entry->>'patch', '') <> ''))
					THEN jsonb_build_object('report', entry->'report') ELSE '{}'::jsonb END ORDER BY position), '[]'::jsonb)
				FROM jsonb_array_elements(coalesce(nullif(document->'jobs', 'null'::jsonb), '[]'::jsonb)) WITH ORDINALITY AS jobs(entry, position))) AS payload
		FROM authorized
	), encoded AS MATERIALIZED (SELECT payload::text AS body FROM projected)
	SELECT CASE WHEN octet_length(body) <= $5 THEN body END FROM encoded`, id, pq.Array(identity.providers), view, job, maxSnapshotRead).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	if data == nil {
		return nil, errSnapshotTooLarge
	}
	return decodeSnapshotRead(ctx, data, view, job)
}
