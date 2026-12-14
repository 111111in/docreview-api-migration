package migration

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

func (s *PostgresStore) scheduleRetirement(id string, enable bool, now time.Time, actor ...string) (*RetirementWatch, error) {
	var watch *RetirementWatch
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var provider string
		if enable {
			var err error
			provider, err = lockMigrationProvider(ctx, tx, id)
			if err != nil {
				return err
			}
		}
		m, err := lockedMigration(ctx, tx, id)
		if err != nil {
			return err
		}
		if enable && (m.Retirement == nil || m.Retirement.NextCheck.IsZero()) {
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM docreview_work AS w
				JOIN docreview_migrations AS m ON m.id = w.migration_id WHERE m.provider = $1 AND w.job_name = ''`,
				provider).Scan(&count); err != nil {
				return err
			}
			if count >= maxRetirements {
				return errAtCapacity
			}
		}
		changed, err := setRetirement(m, enable, now, actor...)
		watch = m.Retirement
		if err != nil || !changed {
			return err
		}
		if err := setWork(ctx, tx, id, "", watch.NextCheck); err != nil {
			return err
		}
		return saveMigration(ctx, tx, m)
	})
	return watch, err
}

func (s *PostgresStore) nextRetirement(time.Time) (*Migration, time.Time, error) {
	m, _, err := s.claimWork(true)
	return m, time.Time{}, err
}

func (s *PostgresStore) abandonRetirement(m *Migration) error {
	return s.abandon(m.ID, "", m.retirementLease)
}

func (s *PostgresStore) finishRetirement(m *Migration, result retirementResult, now time.Time, interval time.Duration) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		current, err := lockedMigration(ctx, tx, m.ID)
		if err != nil {
			return err
		}
		owns, err := ownsLease(ctx, tx, m.ID, "", m.retirementLease)
		if err != nil || !owns {
			return err
		}
		if current.Retirement == nil || current.Retirement.Generation != m.Retirement.Generation {
			return clearLease(ctx, tx, m.ID, "", m.retirementLease)
		}
		recordRetirement(current.Retirement, result, now, interval)
		if err := setWork(ctx, tx, m.ID, "", current.Retirement.NextCheck); err != nil {
			return err
		}
		if err := clearLease(ctx, tx, m.ID, "", m.retirementLease); err != nil {
			return err
		}
		return saveMigration(ctx, tx, current)
	})
}

func (s *PostgresStore) signalRetirements(signal downstreamSignal, now time.Time) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), databaseTimeout)
	defer cancel()
	rows, err := s.db.QueryContext(ctx, `SELECT d.migration_id FROM docreview_downstreams d
		JOIN docreview_work w ON w.migration_id = d.migration_id AND w.job_name = ''
		WHERE d.repo = $1 ORDER BY d.migration_id`, signal.repo)
	if err != nil {
		return 0, err
	}
	ids, err := migrationIDs(rows)
	if err != nil {
		return 0, err
	}
	scheduled := 0
	for _, id := range ids {
		wake := false
		err := postgresTransaction(ctx, s.db, func(tx *sql.Tx) error {
			m, err := lockedMigration(ctx, tx, id)
			if errors.Is(err, errNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if m.Retirement == nil || m.Retirement.NextCheck.IsZero() {
				return nil
			}
			var running bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM docreview_work
				WHERE migration_id = $1 AND job_name = '' AND lease_until > clock_timestamp() AND lease_generation = $2)`,
				id, m.Retirement.Generation).Scan(&running); err != nil {
				return err
			}
			var changed bool
			changed, wake = applyDownstreamSignal(m, signal, now, running)
			if !changed {
				return nil
			}
			if wake {
				if err := setWork(ctx, tx, id, "", m.Retirement.NextCheck); err != nil {
					return err
				}
			}
			return saveMigration(ctx, tx, m)
		})
		if err != nil {
			return scheduled, fmt.Errorf("schedule downstream refresh for %s: %w", id, err)
		}
		if wake {
			scheduled++
		}
	}
	return scheduled, nil
}

// ImportLocalState copies complete snapshots including approvals, reports,
// queued work and retirement evidence. Existing database IDs are preserved.
func (s *PostgresStore) ImportLocalState(dir string) (created, existing int, err error) {
	local, err := OpenStore(dir)
	if err != nil {
		return 0, 0, err
	}
	defer local.Close()
	ids, err := local.list("")
	if err != nil {
		return 0, 0, err
	}
	for _, id := range ids {
		m, err := local.get(id)
		if err != nil {
			return created, existing, err
		}
		if m.ID != id || m.Pull.id() != id {
			return created, existing, fmt.Errorf("migration ID does not match snapshot: %s", id)
		}
		inserted, err := s.insert(m)
		if err != nil {
			return created, existing, err
		}
		if inserted {
			created++
		} else {
			existing++
		}
	}
	return created, existing, nil
}
