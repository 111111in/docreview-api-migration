package migration

import (
	"errors"
	"strconv"
	"testing"
	"time"
)

func TestLocalAdmissionPreservesDeduplicationAndScopes(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	pull, config := postgresFixture(1)
	firstID, err := fillPending(store, pull, config)
	if err != nil {
		store.Close()
		t.Fatal(err)
	}
	config.Provider.Docs = []string{"README.md"}
	last := pull
	last.Number = maxPending - 1
	if _, created, err := store.enqueue(last, config); err != nil || !created {
		store.Close()
		t.Fatalf("could not reach the exact pending limit: %t %v", created, err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if id, created, err := store.enqueue(pull, config); err != nil || created || id != firstID {
		t.Fatalf("existing snapshot was throttled: %q %t %v", id, created, err)
	}
	pull.Number = maxPending
	if _, _, err := store.enqueue(pull, config); !errors.Is(err, errAtCapacity) {
		t.Fatalf("expected quota to survive restart: %v", err)
	}
	pull.Repository = "example/other"
	if _, created, err := store.enqueue(pull, config); !created || err != nil {
		t.Fatalf("other repository inherited unrelated quota: %t %v", created, err)
	}
	// Completed jobs still count in the recent-snapshot budget.
	for i := range maxRecent {
		p := Pull{Repository: "example/rate", Number: i + 1}
		store.summaries[p.id()] = migrationSummary{ID: p.id(), Pull: p, Created: time.Now(), Jobs: map[Status]int{Clean: 1}}
	}
	pull.Repository = "example/rate"
	if _, _, err := store.enqueue(pull, config); !errors.Is(err, errAtCapacity) {
		t.Fatalf("recent snapshot quota did not apply after work completed: %v", err)
	}
}

func TestPostgresAdmissionIsShared(t *testing.T) {
	_, a, b := postgresTestStores(t)
	pull, config := postgresFixture(1)
	firstID, err := fillPending(a, pull, config)
	if err != nil {
		t.Fatal(err)
	}
	if id, created, err := b.enqueue(pull, config); err != nil || created || id != firstID {
		t.Fatalf("other replica did not recognize existing snapshot: %q %t %v", id, created, err)
	}
	type result struct {
		err     error
		created bool
	}
	results := make(chan result, 2)
	config.Provider.Docs = []string{"README.md"}
	for i, store := range []*PostgresStore{a, b} {
		newPull := pull
		newPull.Number = maxPending + i
		go func() {
			_, created, err := store.enqueue(newPull, config)
			results <- result{err, created}
		}()
	}
	accepted, rejected := 0, 0
	for range 2 {
		result := <-results
		switch {
		case result.created && result.err == nil:
			accepted++
		case errors.Is(result.err, errAtCapacity):
			rejected++
		default:
			t.Fatalf("unexpected admission: %+v", result)
		}
	}
	if accepted != 1 || rejected != 1 {
		t.Fatalf("replicas exceeded the shared pending budget: accepted=%d rejected=%d", accepted, rejected)
	}
	testRetirementQuota(t, a, b)
}

func TestLocalRetirementQuota(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	testRetirementQuota(t, store, store)
}

func testRetirementQuota(t *testing.T, first, second StateStore) {
	t.Helper()
	pull, config := postgresFixture(1)
	pull.Repository, config.Provider.GitHub = "example/retirement", "example/retirement"
	now := time.Now().UTC()
	var firstID, lastID string
	for i := range maxRetirements + 1 {
		pull.Number = i + 1
		id, _, err := first.enqueue(pull, config)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			firstID = id
		}
		if i == maxRetirements {
			lastID = id
			break
		}
		if _, err := first.scheduleRetirement(id, true, now, "alice"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := second.scheduleRetirement(lastID, true, now, "alice"); !errors.Is(err, errAtCapacity) {
		t.Fatalf("retirement tracking exceeded its quota: %v", err)
	}
	if _, err := second.scheduleRetirement(firstID, false, now, "bob"); err != nil {
		t.Fatal(err)
	}
	watch, err := second.scheduleRetirement(lastID, true, now, "alice")
	if err != nil || len(watch.History) != 1 || watch.History[0].Actor != "alice" {
		t.Fatalf("retirement quota was not released or activity was not attributed: %+v %v", watch, err)
	}
}

func fillPending(store StateStore, pull Pull, config Config) (string, error) {
	// Leave space for exactly one two-job migration while keeping the hourly
	// limit separate from the pending jobs limit.
	config.Provider.Docs = []string{"README.md"}
	first := pull.id()
	for i := 0; i < (maxPending-2)/2; i++ {
		pull.Number = i + 1
		if _, created, err := store.enqueue(pull, config); err != nil || !created {
			return "", errors.Join(errors.New("enqueue fixture "+strconv.Itoa(i)), err)
		}
	}
	return first, nil
}
