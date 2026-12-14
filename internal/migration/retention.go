package migration

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"
)

// An expired migration keeps its snapshot identity, approval evidence hashes
// and audit. Active work, pending approvals and retryable jobs keep artifacts.
func evidenceEligibleAt(m *Migration) time.Time {
	if m.Retirement != nil && !m.Retirement.NextCheck.IsZero() {
		return time.Time{}
	}
	latest := m.Created
	hasEvidence := false
	for _, job := range m.Jobs {
		switch job.Status {
		case Clean, Approved, Published:
		default:
			return time.Time{}
		}
		hasEvidence = hasEvidence || len(job.Report) > 0 || job.Patch != ""
		for _, event := range job.Audit {
			if event.At.After(latest) {
				latest = event.At
			}
		}
	}
	if watch := m.Retirement; watch != nil {
		hasEvidence = hasEvidence || watch.Report != nil
		for _, at := range []time.Time{watch.CheckedAt, watch.ReportAt} {
			if at.After(latest) {
				latest = at
			}
		}
		for _, event := range watch.History {
			if event.At.After(latest) {
				latest = event.At
			}
		}
	}
	if !hasEvidence {
		return time.Time{}
	}
	return latest
}

func expireEvidence(m *Migration, now time.Time) {
	for i := range m.Jobs {
		m.Jobs[i].Report, m.Jobs[i].Patch = nil, ""
	}
	if m.Retirement != nil {
		m.Retirement.Report = nil
		m.Retirement.ReportAt = time.Time{}
	}
	m.EvidenceExpiredAt = now
}

func (s *Store) pruneEvidence(ctx context.Context, cutoff, now time.Time, limit int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, id := range s.ids {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		summary := s.summaries[id]
		if summary.evidenceEligible.IsZero() || !summary.evidenceEligible.Before(cutoff) {
			continue
		}
		m, err := s.read(id)
		if err != nil {
			return count, err
		}
		expireEvidence(m, now)
		if err := s.save(m); err != nil {
			return count, err
		}
		count++
		if count == limit {
			break
		}
	}
	return count, nil
}

func (s *PostgresStore) pruneEvidence(ctx context.Context, cutoff, now time.Time, limit int) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	count := 0
	err := postgresTransaction(ctx, s.db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT document FROM docreview_migrations AS m
			WHERE updated_at < $1
				AND NOT EXISTS (SELECT 1 FROM docreview_work AS w WHERE w.migration_id = m.id)
				AND NOT EXISTS (
					SELECT 1 FROM jsonb_array_elements(COALESCE(NULLIF(m.document->'jobs', 'null'::jsonb), '[]'::jsonb)) AS job
					WHERE job->>'status' NOT IN ('clean', 'approved', 'draft_opened')
				)
				AND (
					jsonb_typeof(document #> '{retirement,last_report}') = 'object'
					OR EXISTS (
						SELECT 1 FROM jsonb_array_elements(COALESCE(NULLIF(document->'jobs', 'null'::jsonb), '[]'::jsonb)) AS job
						WHERE COALESCE(job->>'patch', '') <> '' OR job->>'report' IS NOT NULL
					)
				)
			ORDER BY updated_at, id LIMIT $2 FOR UPDATE SKIP LOCKED`, cutoff, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		var batch []Migration
		for rows.Next() {
			var raw []byte
			var m Migration
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			if err := json.Unmarshal(raw, &m); err != nil {
				return err
			}
			at := evidenceEligibleAt(&m)
			if !at.IsZero() && at.Before(cutoff) {
				batch = append(batch, m)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for i := range batch {
			expireEvidence(&batch[i], now)
			if err := saveMigration(ctx, tx, &batch[i]); err != nil {
				return err
			}
		}
		count = len(batch)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func (w *Worker) runRetention(ctx context.Context) error {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for ctx.Err() == nil {
		now := time.Now().UTC()
		count, err := w.store.pruneEvidence(ctx, now.Add(-w.evidenceRetention), now, 16)
		if err != nil && ctx.Err() == nil {
			slog.Warn("could not expire old migration artifacts", "error", err)
		}
		if count == 16 && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
	return nil
}
