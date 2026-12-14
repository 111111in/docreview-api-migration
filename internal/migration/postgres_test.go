package migration

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"docreview/internal/impact"
	"docreview/internal/review"

	"github.com/lib/pq"
)

// An isolated schema prevents the integration tests from changing any other database state.
func postgresTestStores(t *testing.T) (string, *PostgresStore, *PostgresStore) {
	t.Helper()
	dsn := os.Getenv("DOCREVIEW_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("DOCREVIEW_TEST_POSTGRES_DSN is not configured")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("DOCREVIEW_TEST_POSTGRES_DSN must be a PostgreSQL URL")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal("invalid test database connection options")
	}
	schema := "docreview_test_" + strings.ToLower(rand.Text())
	ctx, cancel := context.WithTimeout(t.Context(), databaseTimeout)
	defer cancel()
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), databaseTimeout)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
		admin.Close()
	})
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()
	open := func() *PostgresStore {
		store, err := OpenPostgres(t.Context(), u.String(), query.Get("sslmode") == "disable")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		return store
	}
	return u.String(), open(), open()
}

func TestPostgresLocalConnectorRejectsRemoteHostaddr(t *testing.T) {
	connector, err := postgresConnector("host=localhost hostaddr=192.0.2.1 user=docreview sslmode=disable", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := connector.Connect(t.Context()); !errors.Is(err, errRemotePostgres) {
		t.Fatalf("expected refusal before dialing a non-loopback address, got %v", err)
	}
}

func TestPostgresEvidenceQuotaAllowsMetadataAndRejectsNewArtifacts(t *testing.T) {
	_, store, _ := postgresTestStores(t)
	pull, config := postgresFixture(12)
	id, _, err := store.enqueue(pull, config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(t.Context(), "UPDATE docreview_evidence_budget SET bytes = $1", maxStoredEvidence); err != nil {
		t.Fatal(err)
	}
	if err := store.edit(id, "client", func(job *Job) error {
		job.Report = json.RawMessage(`{"evidence":"sample"}`)
		return nil
	}); !errors.Is(err, errEvidenceStorageFull) {
		t.Fatalf("expected quota rejection, got %v", err)
	}
	if err := store.edit(id, "client", func(job *Job) error {
		job.Error = "metadata only"
		return nil
	}); err != nil {
		t.Fatalf("metadata updates should work at the evidence quota: %v", err)
	}
}

func TestPostgresRejectsPlaintextWithDefaultSettings(t *testing.T) {
	dsn := os.Getenv("DOCREVIEW_TEST_POSTGRES_DSN")
	u, err := url.Parse(dsn)
	if err != nil || u.Query().Get("sslmode") != "disable" {
		t.Skip("requires a loopback PostgreSQL test instance without TLS")
	}
	if store, err := OpenPostgres(t.Context(), dsn, false); err == nil {
		store.Close()
		t.Fatal("default settings accepted a plaintext PostgreSQL connection")
	} else if !errors.Is(err, pq.ErrSSLNotSupported) {
		t.Fatalf("expected PostgreSQL to refuse TLS, got %v", err)
	}
}

func TestPostgresVerifiesTLSHostname(t *testing.T) {
	u, err := url.Parse(os.Getenv("DOCREVIEW_TEST_POSTGRES_DSN"))
	if err != nil || u.Hostname() != "localhost" || u.Query().Get("sslrootcert") == "" {
		t.Skip("requires a TLS PostgreSQL test instance on localhost and an explicit CA file")
	}
	store, err := OpenPostgres(t.Context(), u.String(), false)
	if err != nil {
		t.Fatal(err)
	}
	store.Close()
	query := u.Query()
	query.Set("hostaddr", "127.0.0.1")
	query.Set("sslmode", "require")
	u.Host = net.JoinHostPort("wrong-name.invalid", u.Port())
	u.RawQuery = query.Encode()
	store, err = OpenPostgres(t.Context(), u.String(), false)
	if err == nil {
		store.Close()
		t.Fatal("default settings accepted a mismatched certificate hostname")
	}
	var mismatch x509.HostnameError
	if !errors.As(err, &mismatch) {
		t.Fatalf("expected certificate hostname verification error, got %v", err)
	}
}

func postgresFixture(number int) (Pull, Config) {
	provider := Provider{GitHub: "example/api", Repo: ".", Spec: "openapi.yaml"}
	return Pull{Repository: provider.GitHub, Number: number, Base: strings.Repeat("a", 40), Head: strings.Repeat("b", 40)},
		Config{Provider: provider, Consumers: []Consumer{{
			Consumer: impact.Consumer{Name: "client", Repo: ".", Ref: "main", Roots: []string{"."}, Hosts: []string{"api.example.test"}},
			GitHub:   "example/client", Branch: "main", Checks: []RequiredCheck{{Name: "contract", App: "fixture-ci"}},
		}}}
}

func TestPostgresParallelClaimSkipsLockedAndDeduplicates(t *testing.T) {
	_, first, second := postgresTestStores(t)
	pull, config := postgresFixture(10)
	id, created, err := first.enqueue(pull, config)
	if err != nil || !created {
		t.Fatalf("enqueue: %s %t %v", id, created, err)
	}
	if id2, created, err := second.enqueue(pull, config); err != nil || created || id2 != id {
		t.Fatalf("duplicate delivery: %s %t %v", id2, created, err)
	}
	pull.Number++
	other, _, err := first.enqueue(pull, config)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := first.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := lockedMigration(t.Context(), tx, id); err != nil {
		t.Fatal(err)
	}
	m, j, err := second.claim()
	if err != nil || m == nil || j == nil || m.ID != other {
		t.Fatalf("a locked migration blocked independent work: %+v %v", m, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	m, j, err = first.claim()
	if err != nil || m == nil || j == nil || m.ID != id || j.Attempts != 1 {
		t.Fatalf("first job was not claimed after unlock: %+v %v", m, err)
	}
	if _, j, err := second.claim(); err != nil || j != nil {
		t.Fatalf("an active job was claimed twice: %+v %v", j, err)
	}
}

func TestPostgresLeaseTakeoverAfterProcessExit(t *testing.T) {
	dsn, first, second := postgresTestStores(t)
	pull, config := postgresFixture(20)
	id, _, err := first.enqueue(pull, config)
	if err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(t.TempDir(), "lease")
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestPostgresClaimChild$")
	cmd.Env = append(os.Environ(), "DOCREVIEW_TEST_CHILD_DSN="+dsn, "DOCREVIEW_TEST_CHILD_TOKEN_PATH="+tokenPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("claim process failed: %v\n%s", err, out)
	}
	token, err := os.ReadFile(tokenPath)
	if err != nil || len(token) == 0 {
		t.Fatalf("claim process did not record a lease: %v", err)
	}
	dead := &Job{Name: "client", lease: string(token)}
	if _, j, err := second.claim(); err != nil || j != nil {
		t.Fatalf("a live lease must remain exclusive after disconnect: %+v %v", j, err)
	}
	recovered := waitForPostgresJob(t, second)
	if recovered.Attempts != 2 || recovered.lease == dead.lease {
		t.Fatalf("lease was not reassigned: attempts=%d", recovered.Attempts)
	}
	if err := first.editClaimed(id, dead, func(j *Job) error { j.transition(Failed, "obsolete"); return nil }); !errors.Is(err, errLeaseLost) {
		t.Fatalf("the expired worker could change the new result: %v", err)
	}
	if err := second.editClaimed(id, recovered, func(j *Job) error { j.transition(Ready, "resumed"); return nil }); err != nil {
		t.Fatal(err)
	}
	m, err := first.get(id)
	if err != nil || m.Jobs[0].Status != Ready || len(m.Jobs[0].Audit) != 4 {
		t.Fatalf("unexpected durable job result: %+v %v", m, err)
	}
}

func TestPostgresClaimChild(t *testing.T) {
	path := os.Getenv("DOCREVIEW_TEST_CHILD_TOKEN_PATH")
	if path == "" {
		t.Skip("child lease process")
	}
	dsn := os.Getenv("DOCREVIEW_TEST_CHILD_DSN")
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenPostgres(t.Context(), dsn, u.Query().Get("sslmode") == "disable")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.leaseFor = 4 * time.Second
	_, j, err := store.claim()
	if err != nil || j == nil {
		t.Fatalf("child could not claim the task: %v", err)
	}
	if err := os.WriteFile(path, []byte(j.lease), 0600); err != nil {
		t.Fatal(err)
	}
}

func waitForPostgresJob(t *testing.T, store *PostgresStore) *Job {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	timer := time.NewTicker(70 * time.Millisecond)
	defer timer.Stop()
	for {
		_, j, err := store.claim()
		if err != nil {
			t.Fatal(err)
		}
		if j != nil {
			return j
		}
		select {
		case <-ctx.Done():
			t.Fatal("expired work was not reclaimed")
		case <-timer.C:
		}
	}
}

func TestPostgresImportApprovalsAndRetirement(t *testing.T) {
	_, first, second := postgresTestStores(t)
	dir := t.TempDir()
	local, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	pull, config := postgresFixture(30)
	id, _, err := local.enqueue(pull, config)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.edit(id, "client", func(j *Job) error {
		j.Patch, j.PatchSHA, j.Revision = "fixture-patch", strings.Repeat("c", 64), pull.Base
		j.Report = json.RawMessage(`{"finding":true}`)
		j.transition(Ready, "checked")
		j.transition(PublishQueued, "approved")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := local.scheduleRetirement(id, true, now); err != nil {
		t.Fatal(err)
	}
	local.Close()
	if created, existing, err := first.ImportLocalState(dir); err != nil || created != 1 || existing != 0 {
		t.Fatalf("import: %d inserted, %d existing, %v", created, existing, err)
	}
	if created, existing, err := second.ImportLocalState(dir); err != nil || created != 0 || existing != 1 {
		t.Fatalf("repeat import: %d inserted, %d existing, %v", created, existing, err)
	}
	_, j, err := second.claim()
	if err != nil || j == nil || j.Status != Publishing || j.Patch != "fixture-patch" || j.Revision != pull.Base ||
		j.PatchSHA != strings.Repeat("c", 64) || !json.Valid(j.Report) || j.Audit[2].Note != "approved" {
		t.Fatalf("approved draft job changed during import: %+v %v", j, err)
	}
	watch, _, err := first.nextRetirement(now)
	if err != nil || watch == nil || watch.ID != id {
		t.Fatalf("retirement work was not imported: %+v %v", watch, err)
	}
	signal := downstreamSignal{repo: "example/client", branch: "main", id: "completion-a"}
	if n, err := second.signalRetirements(signal, now); n != 1 || err != nil {
		t.Fatalf("refresh: %d %v", n, err)
	}
	if n, err := first.signalRetirements(signal, now); n != 0 || err != nil {
		t.Fatalf("replayed event: %d %v", n, err)
	}
	if err := first.finishRetirement(watch, retirementResult{state: RetirementReady}, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	refreshed, _, err := second.nextRetirement(now)
	if err != nil || refreshed == nil || refreshed.retirementLease == watch.retirementLease ||
		refreshed.Retirement.Generation == watch.Retirement.Generation || refreshed.Retirement.State != RetirementPending {
		t.Fatalf("the old evaluation overwrote the cross-instance refresh: %+v %v", refreshed, err)
	}
	if err := second.finishRetirement(refreshed, retirementResult{state: RetirementBlocked}, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	m, err := first.get(id)
	if err != nil || m.Retirement.State != RetirementBlocked {
		t.Fatalf("fresh evidence was not committed: %+v %v", m, err)
	}
}

func TestPostgresWorkerPollsForAnotherInstancesWork(t *testing.T) {
	_, workerStore, receiver := postgresTestStores(t)
	config, pull := fixtures(t, t.TempDir())
	config.Provider.Docs = nil
	config.Consumers = config.Consumers[:1]
	idle := &postgresIdleObserver{StateStore: workerStore, observed: make(chan struct{})}
	worker := NewWorker(idle, review.Options{Mode: review.Links}, "")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- worker.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-idle.observed:
	case <-time.After(10 * time.Second):
		t.Fatal("worker never reached its idle poll")
	}
	id, _, err := receiver.enqueue(pull, config)
	if err != nil {
		t.Fatal(err)
	}
	timeout, stop := context.WithTimeout(t.Context(), 45*time.Second)
	defer stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		m, err := receiver.get(id)
		if err != nil {
			t.Fatal(err)
		}
		if m.Jobs[0].Status == Ready {
			if m.Jobs[0].Patch == "" || m.Jobs[0].Attempts != 1 {
				t.Fatalf("unexpected worker result: %+v", m.Jobs[0])
			}
			return
		}
		if m.Jobs[0].Status == Failed {
			t.Fatalf("distributed worker failed: %s", m.Jobs[0].Error)
		}
		select {
		case <-timeout.Done():
			t.Fatal("worker never observed the remote enqueue")
		case <-ticker.C:
		}
	}
}

type postgresIdleObserver struct {
	StateStore
	observed chan struct{}
	once     sync.Once
}

func (s *postgresIdleObserver) claim() (*Migration, *Job, error) {
	m, job, err := s.StateStore.claim()
	if err == nil && job == nil {
		s.once.Do(func() { close(s.observed) })
	}
	return m, job, err
}
