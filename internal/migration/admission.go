package migration

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

const (
	admissionWindow = time.Hour
	maxRecent       = 60
	maxPending      = 64
	maxRetirements  = 16
)

var errAtCapacity = errors.New("upstream migration quota exceeded")

func (s *Store) checkAdmission(m *Migration) error {
	recent := 0
	cutoff := m.Created.Add(-admissionWindow)
	for _, item := range s.summaries {
		if !strings.EqualFold(item.Pull.Repository, m.Pull.Repository) {
			continue
		}
		if !item.Created.Before(cutoff) {
			recent++
		}
		if recent >= maxRecent {
			return errAtCapacity
		}
	}
	if s.pendingJobs(m.Pull.Repository)+len(m.Jobs) > maxPending {
		return errAtCapacity
	}
	return nil
}

func (s *Store) pendingJobs(repository string) int {
	pending := 0
	for _, item := range s.summaries {
		if strings.EqualFold(item.Pull.Repository, repository) {
			pending += item.Jobs[Queued] + item.Jobs[Analyzing] + item.Jobs[PublishQueued] + item.Jobs[Publishing]
		}
	}
	return pending
}

func lockAdmission(ctx context.Context, tx *sql.Tx, provider string) error {
	_, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 727923297833003002))", provider)
	return err
}

func lockMigrationProvider(ctx context.Context, tx *sql.Tx, id string) (string, error) {
	var provider string
	err := tx.QueryRowContext(ctx, "SELECT provider FROM docreview_migrations WHERE id = $1", id).Scan(&provider)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errNotFound
	}
	if err != nil {
		return "", err
	}
	return provider, lockAdmission(ctx, tx, provider)
}

func pendingPostgresJobs(ctx context.Context, tx *sql.Tx, provider string) (int, error) {
	var pending int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FROM docreview_work AS w JOIN docreview_migrations AS m ON m.id = w.migration_id
		WHERE m.provider = $1 AND w.job_name <> ''`, provider).Scan(&pending)
	return pending, err
}

// Serializing admission for one provider keeps multiple server replicas within
// the same budget. The migration rows also preserve the budget across restarts.
func checkPostgresAdmission(ctx context.Context, tx *sql.Tx, m *Migration) (duplicate bool, err error) {
	provider := strings.ToLower(m.Pull.Repository)
	if err := lockAdmission(ctx, tx, provider); err != nil {
		return false, err
	}
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM docreview_migrations WHERE id = $1)", m.ID).Scan(&duplicate); err != nil || duplicate {
		return duplicate, err
	}
	var recent int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM docreview_migrations WHERE provider = $1 AND created_at >= $2`,
		provider, m.Created.Add(-admissionWindow)).Scan(&recent); err != nil {
		return false, err
	}
	if recent >= maxRecent {
		return false, errAtCapacity
	}
	pending, err := pendingPostgresJobs(ctx, tx, provider)
	if err != nil {
		return false, err
	}
	if pending+len(m.Jobs) > maxPending {
		return false, errAtCapacity
	}
	return false, nil
}
