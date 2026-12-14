package migration

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strings"
	"time"

	"github.com/lib/pq"
)

//go:embed postgres_schema.sql
var postgresSchema string

type PostgresStore struct {
	db       *sql.DB
	leaseFor time.Duration
}

const (
	taskTimeout     = 3 * time.Minute
	databaseTimeout = 15 * time.Second
)

func OpenPostgres(ctx context.Context, dsn string, allowLocal bool) (*PostgresStore, error) {
	connector, err := postgresConnector(dsn, allowLocal)
	if err != nil {
		return nil, err
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(24)
	db.SetMaxIdleConns(8)
	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	if err := postgresTransaction(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(727923297833003001)"); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, postgresSchema)
		return err
	}); err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize PostgreSQL migration store: %w", err)
	}
	return &PostgresStore{db: db, leaseFor: taskTimeout + time.Minute}, nil
}

func postgresConnector(dsn string, allowLocal bool) (*pq.Connector, error) {
	invalid := errors.New("invalid PostgreSQL connection settings")
	cfg, err := pq.NewConfig(dsn)
	if err != nil {
		// Driver configuration errors may contain values from the connection string.
		return nil, invalid
	}
	if !allowLocal {
		cfg.SSLMode = pq.SSLModeVerifyFull
	}
	if cfg.ConnectTimeout <= 0 || cfg.ConnectTimeout > databaseTimeout {
		cfg.ConnectTimeout = databaseTimeout
	}
	connector, err := pq.NewConnectorConfig(cfg)
	if err != nil {
		return nil, invalid
	}
	if allowLocal {
		connector.Dialer(localPostgresDialer{})
	}
	return connector, nil
}

var errRemotePostgres = errors.New("-allow-local-postgres requires a loopback address or local Unix socket")

type localPostgresDialer struct{}

func (d localPostgresDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

func (d localPostgresDialer) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return d.DialContext(ctx, network, address)
}

func (localPostgresDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	var d net.Dialer
	if network == "unix" && (filepath.IsAbs(address) || strings.HasPrefix(address, "@")) {
		return d.DialContext(ctx, network, address)
	}
	if network != "tcp" {
		return nil, errRemotePostgres
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, errRemotePostgres
	}
	if strings.EqualFold(host, "localhost") {
		// Resolve localhost without DNS or hosts-file aliases.
		conn, err := d.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
		if err == nil {
			return conn, nil
		}
		return d.DialContext(ctx, network, net.JoinHostPort("::1", port))
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return nil, errRemotePostgres
	}
	return d.DialContext(ctx, network, address)
}

func (s *PostgresStore) Close() error { return s.db.Close() }

// A notification wakes the local worker. Polling also picks up work added by
// other processes and expired leases.
func (s *PostgresStore) pollInterval() time.Duration { return time.Second }

func postgresTransaction(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) transaction(fn func(context.Context, *sql.Tx) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), databaseTimeout)
	defer cancel()
	return postgresTransaction(ctx, s.db, func(tx *sql.Tx) error { return fn(ctx, tx) })
}

func decodeMigration(row *sql.Row) (*Migration, error) {
	var data []byte
	if err := row.Scan(&data); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errNotFound
		}
		return nil, err
	}
	var m Migration
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("decode shared migration: %w", err)
	}
	return &m, nil
}

func (s *PostgresStore) get(id string) (*Migration, error) {
	return s.getForProviders(context.Background(), id, nil)
}

func (s *PostgresStore) getScoped(ctx context.Context, id string, identity principal) (*Migration, error) {
	if identity.name == "" {
		return nil, errNotFound
	}
	return s.getForProviders(ctx, id, identity.providers)
}

func (s *PostgresStore) getForProviders(ctx context.Context, id string, providers []string) (*Migration, error) {
	if !idPattern.MatchString(id) {
		return nil, errNotFound
	}
	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	return decodeMigration(s.db.QueryRowContext(ctx, `SELECT document FROM docreview_migrations
		WHERE id = $1 AND ($2::text[] IS NULL OR provider = ANY($2))`, id, pq.Array(providers)))
}

func lockedMigration(ctx context.Context, tx *sql.Tx, id string) (*Migration, error) {
	return decodeMigration(tx.QueryRowContext(ctx, "SELECT document FROM docreview_migrations WHERE id = $1 FOR UPDATE", id))
}

func saveMigration(ctx context.Context, tx *sql.Tx, m *Migration) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE docreview_migrations SET document = $2::jsonb, updated_at = now() WHERE id = $1", m.ID, string(data))
	return err
}

func migrationIDs(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (s *PostgresStore) enqueue(p Pull, c Config, actor ...string) (string, bool, error) {
	m := newMigration(p, c, actor...)
	created, err := s.insertMigration(&m, true)
	return m.ID, created, err
}

func (s *PostgresStore) insert(m *Migration) (bool, error) {
	return s.insertMigration(m, false)
}

func (s *PostgresStore) insertMigration(m *Migration, enforceAdmission bool) (bool, error) {
	created := false
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if enforceAdmission {
			duplicate, err := checkPostgresAdmission(ctx, tx, m)
			if err != nil || duplicate {
				return err
			}
		}
		data, err := json.Marshal(m)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO docreview_migrations (id, provider, created_at, document)
			VALUES ($1, $2, $3, $4::jsonb) ON CONFLICT (id) DO NOTHING`, m.ID, strings.ToLower(m.Pull.Repository), m.Created, string(data))
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		for _, job := range m.Jobs {
			if job.Target != nil && job.Target.GitHub != "" {
				if _, err := tx.ExecContext(ctx, `INSERT INTO docreview_downstreams (repo, migration_id)
					VALUES ($1, $2) ON CONFLICT DO NOTHING`, strings.ToLower(job.Target.GitHub), m.ID); err != nil {
					return err
				}
			}
			if jobScheduled(job.Status) {
				if err := setWork(ctx, tx, m.ID, job.Name, m.Created); err != nil {
					return err
				}
			}
		}
		if m.Retirement != nil && !m.Retirement.NextCheck.IsZero() {
			if err := setWork(ctx, tx, m.ID, "", m.Retirement.NextCheck); err != nil {
				return err
			}
		}
		created = true
		return nil
	})
	return created && err == nil, err
}

func setWork(ctx context.Context, tx *sql.Tx, id, name string, due time.Time) error {
	if due.IsZero() {
		_, err := tx.ExecContext(ctx, "DELETE FROM docreview_work WHERE migration_id = $1 AND job_name = $2", id, name)
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO docreview_work (migration_id, job_name, available_at) VALUES ($1, $2, $3)
		ON CONFLICT (migration_id, job_name) DO UPDATE SET available_at = excluded.available_at`, id, name, due)
	return err
}

func clearLease(ctx context.Context, tx *sql.Tx, id, name, token string) error {
	_, err := tx.ExecContext(ctx, `UPDATE docreview_work SET lease_token = NULL, lease_until = NULL
		WHERE migration_id = $1 AND job_name = $2 AND lease_token = $3`, id, name, token)
	return err
}

func ownsLease(ctx context.Context, tx *sql.Tx, id, name, token string) (bool, error) {
	var owns bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM docreview_work WHERE migration_id = $1 AND job_name = $2
		AND lease_token = $3 AND lease_until > clock_timestamp())`, id, name, token).Scan(&owns)
	return owns, err
}

func (s *PostgresStore) claim() (*Migration, *Job, error) {
	m, job, err := s.claimWork(false)
	if m == nil || err != nil {
		return nil, nil, err
	}
	j, err := m.job(job)
	return m, j, err
}

func (s *PostgresStore) claimWork(retirement bool) (*Migration, string, error) {
	var m *Migration
	var name string
	err := s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var data []byte
		// All writers lock the parent first. Lock skipping lets another
		// process claim work without waiting on an unrelated migration.
		err := tx.QueryRowContext(ctx, `SELECT m.document, w.job_name
			FROM docreview_work w JOIN docreview_migrations m ON m.id = w.migration_id
			WHERE (w.job_name = '') = $1 AND w.available_at <= clock_timestamp()
			  AND (w.lease_until IS NULL OR w.lease_until <= clock_timestamp())
			ORDER BY w.available_at, w.migration_id, w.job_name LIMIT 1 FOR UPDATE OF m SKIP LOCKED`, retirement).Scan(&data, &name)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var selected Migration
		if err := json.Unmarshal(data, &selected); err != nil {
			return err
		}
		var generation uint64
		if retirement {
			if selected.Retirement == nil {
				return fmt.Errorf("retirement work has no watch")
			}
			generation = selected.Retirement.Generation
		}
		token := rand.Text()
		// Recheck the work row under the parent lock before assigning it.
		result, err := tx.ExecContext(ctx, `UPDATE docreview_work SET lease_token = $3, lease_generation = $4,
			lease_until = clock_timestamp() + ($5 * interval '1 millisecond')
			WHERE migration_id = $1 AND job_name = $2 AND available_at <= clock_timestamp()
			  AND (lease_until IS NULL OR lease_until <= clock_timestamp())`, selected.ID, name, token, generation, s.leaseFor.Milliseconds())
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		if retirement {
			selected.retirementLease = token
		} else {
			job, err := selected.job(name)
			if err != nil {
				return err
			}
			if err := startJob(job); err != nil {
				return err
			}
			job.lease = token
			if err := saveMigration(ctx, tx, &selected); err != nil {
				return err
			}
		}
		m = &selected
		return nil
	})
	return m, name, err
}

func (s *PostgresStore) edit(id, name string, fn func(*Job) error) error {
	return s.editJob(id, name, "", fn)
}

func (s *PostgresStore) editClaimed(id string, job *Job, fn func(*Job) error) error {
	if job.lease == "" {
		return errLeaseLost
	}
	return s.editJob(id, job.Name, job.lease, fn)
}

func (s *PostgresStore) editJob(id, name, token string, fn func(*Job) error) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		var provider string
		if token == "" {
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
		j, err := m.job(name)
		if err != nil {
			return err
		}
		if token != "" {
			owns, err := ownsLease(ctx, tx, id, name, token)
			if err != nil {
				return err
			}
			if !owns {
				return errLeaseLost
			}
		}
		before := j.Status
		if err := fn(j); err != nil {
			return err
		}
		if !jobScheduled(before) && jobScheduled(j.Status) {
			if provider == "" {
				return errConflict
			}
			pending, err := pendingPostgresJobs(ctx, tx, provider)
			if err != nil {
				return err
			}
			if pending >= maxPending {
				return errAtCapacity
			}
		}
		switch {
		case jobQueued(j.Status) && j.Status != before:
			if err := setWork(ctx, tx, id, name, time.Now().UTC()); err != nil {
				return err
			}
		case jobScheduled(before) && !jobScheduled(j.Status):
			if err := setWork(ctx, tx, id, name, time.Time{}); err != nil {
				return err
			}
		}
		return saveMigration(ctx, tx, m)
	})
}

func (s *PostgresStore) abandonJob(id string, j *Job) error {
	return s.abandon(id, j.Name, j.lease)
}

func (s *PostgresStore) abandon(id, name, token string) error {
	return s.transaction(func(ctx context.Context, tx *sql.Tx) error {
		if _, err := lockedMigration(ctx, tx, id); err != nil {
			return err
		}
		return clearLease(ctx, tx, id, name, token)
	})
}
