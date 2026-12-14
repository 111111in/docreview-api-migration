package migration

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"
)

var errLookupLimited = errors.New("GitHub lookup budget exhausted")

type operatorKey struct{}

type lookupBudget struct {
	mu     sync.Mutex
	minute time.Time
	total  int
	users  map[string]int
}

func (b *lookupBudget) allow(name string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.users == nil || !now.Before(b.minute.Add(time.Minute)) {
		b.minute, b.total, b.users = now, 0, make(map[string]int)
	}
	if b.total >= 120 || b.users[name] >= 30 {
		return false
	}
	b.total++
	b.users[name]++
	return true
}

type pendingChecks struct {
	done  chan struct{}
	reads []CheckResult
	err   error
}

type checkLookups struct {
	mu      sync.Mutex
	entries map[string]*pendingChecks
}

// Share in-flight reads only. A check run can change on the same commit.
func (g *github) draftCheckRuns(ctx context.Context, repo, revision string, rules []RequiredCheck) ([]CheckResult, error) {
	if ctx.Value(operatorKey{}) == nil {
		return g.requiredChecks(ctx, repo, revision, rules)
	}
	var key strings.Builder
	key.WriteString(repo + "\x00" + revision)
	for _, rule := range rules {
		key.WriteString("\x00" + rule.Name + "\x00" + rule.App + "\x00" + strconv.FormatInt(rule.WorkflowID, 10))
	}
	id := key.String()
	lookups := &g.checkLookups
	lookups.mu.Lock()
	if existing := lookups.entries[id]; existing != nil {
		lookups.mu.Unlock()
		select {
		case <-existing.done:
			return existing.reads, existing.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if len(lookups.entries) >= 128 {
		lookups.mu.Unlock()
		return nil, errLookupLimited
	}
	current := &pendingChecks{done: make(chan struct{})}
	if lookups.entries == nil {
		lookups.entries = make(map[string]*pendingChecks)
	}
	lookups.entries[id] = current
	lookups.mu.Unlock()

	results, err := g.requiredChecks(ctx, repo, revision, rules)
	lookups.mu.Lock()
	current.reads, current.err = results, err
	delete(lookups.entries, id)
	close(current.done)
	lookups.mu.Unlock()
	return results, err
}
