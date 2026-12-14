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

type cachedChecks struct {
	done  chan struct{}
	reads []CheckResult
	err   error
	until time.Time
}

type checkCache struct {
	mu      sync.Mutex
	entries map[string]*cachedChecks
}

// Cache immutable check queries by commit and policy. The draft and target
// branch are checked live around each request, including cache hits.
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
	cache := &g.checkCache
	cache.mu.Lock()
	now := time.Now()
	for k, entry := range cache.entries {
		if !entry.until.IsZero() && !now.Before(entry.until) {
			delete(cache.entries, k)
		}
	}
	if existing := cache.entries[id]; existing != nil {
		cache.mu.Unlock()
		select {
		case <-existing.done:
			return existing.reads, existing.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if len(cache.entries) >= 128 {
		cache.mu.Unlock()
		return nil, errLookupLimited
	}
	current := &cachedChecks{done: make(chan struct{})}
	if cache.entries == nil {
		cache.entries = make(map[string]*cachedChecks)
	}
	cache.entries[id] = current
	cache.mu.Unlock()

	results, err := g.requiredChecks(ctx, repo, revision, rules)
	cache.mu.Lock()
	current.reads, current.err = results, err
	if err != nil {
		delete(cache.entries, id)
	} else {
		current.until = time.Now().Add(15 * time.Second)
	}
	close(current.done)
	cache.mu.Unlock()
	return results, err
}
