package migration

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

type migrationSummary struct {
	ID               string          `json:"id"`
	Pull             Pull            `json:"pull_request"`
	Created          time.Time       `json:"created_at"`
	Jobs             map[Status]int  `json:"job_counts"`
	Retirement       RetirementState `json:"retirement_state,omitempty"`
	evidenceEligible time.Time
}

func summarizeMigration(m *Migration) migrationSummary {
	summary := migrationSummary{ID: m.ID, Pull: m.Pull, Created: m.Created, Jobs: make(map[Status]int)}
	for _, job := range m.Jobs {
		summary.Jobs[job.Status]++
	}
	if m.Retirement != nil {
		summary.Retirement = m.Retirement.State
	}
	summary.evidenceEligible = evidenceEligibleAt(m)
	return summary
}

type browseCursor struct {
	at time.Time
	id string
}

func newestFirst(a, b browseCursor) int {
	if order := b.at.Compare(a.at); order != 0 {
		return order
	}
	return strings.Compare(b.id, a.id)
}

func (c browseCursor) encode() string {
	return base64.RawURLEncoding.EncodeToString([]byte(c.at.UTC().Format(time.RFC3339Nano) + "/" + c.id))
}

func decodeBrowseCursor(value string) (browseCursor, error) {
	var cursor browseCursor
	if value == "" {
		return cursor, nil
	}
	if len(value) > 160 {
		return cursor, errors.New("invalid cursor")
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	stamp, id, _ := strings.Cut(string(raw), "/")
	at, parseErr := time.Parse(time.RFC3339Nano, stamp)
	if err != nil || parseErr != nil || at.IsZero() || !idPattern.MatchString(id) {
		return cursor, errors.New("invalid cursor")
	}
	return browseCursor{at, id}, nil
}

type browseQuery struct {
	provider string
	number   int
	before   browseCursor
	limit    int
	allowed  []string
}

func (s *Store) browse(ctx context.Context, query browseQuery) ([]migrationSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	start := 0
	if query.before.id != "" {
		var exact bool
		start, exact = slices.BinarySearchFunc(s.newest, query.before, newestFirst)
		if exact {
			start++
		}
	}
	items := make([]migrationSummary, 0, min(query.limit, len(s.newest)-start))
	for _, key := range s.newest[start:] {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		item := s.summaries[key.id]
		if query.provider != "" && !strings.EqualFold(item.Pull.Repository, query.provider) ||
			query.number != 0 && query.number != item.Pull.Number ||
			query.allowed != nil && !slices.Contains(query.allowed, strings.ToLower(item.Pull.Repository)) {
			continue
		}
		items = append(items, item)
		if len(items) == query.limit {
			break
		}
	}
	return items, ctx.Err()
}

func (s *PostgresStore) browse(ctx context.Context, query browseQuery) ([]migrationSummary, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseTimeout)
	defer cancel()
	var before any
	if query.before.id != "" {
		before = query.before.at
	}
	rows, err := s.db.QueryContext(ctx, `
		WITH page AS MATERIALIZED (
			SELECT id, created_at, document
			FROM docreview_migrations
			WHERE ($1 = '' OR provider = $1)
				AND ($2::bigint = 0 OR (document #>> '{pull_request,number}')::bigint = $2)
				AND ($3::timestamptz IS NULL OR (created_at, id) < ($3, $4))
				AND ($6::text[] IS NULL OR provider = ANY($6))
			ORDER BY created_at DESC, id DESC
			LIMIT $5
		)
		SELECT id, created_at, document->'pull_request',
			COALESCE(document #>> '{retirement,state}', ''),
			jsonb_path_query_array(document, '$.jobs[*].status')
		FROM page ORDER BY created_at DESC, id DESC`,
		query.provider, query.number, before, query.before.id, query.limit, pq.Array(query.allowed))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []migrationSummary{}
	for rows.Next() {
		var item migrationSummary
		var pullData, jobData []byte
		if err := rows.Scan(&item.ID, &item.Created, &pullData, &item.Retirement, &jobData); err != nil {
			return nil, err
		}
		var statuses []Status
		if err := errors.Join(json.Unmarshal(pullData, &item.Pull), json.Unmarshal(jobData, &statuses)); err != nil {
			return nil, err
		}
		item.Jobs = make(map[Status]int, len(statuses))
		for _, status := range statuses {
			item.Jobs[status]++
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (h handler) browsePage(w http.ResponseWriter, r *http.Request) ([]migrationSummary, string, bool) {
	params := r.URL.Query()
	provider := strings.ToLower(strings.TrimSpace(params.Get("provider")))
	limit, number := 20, 0
	if value := params.Get("limit"); value != "" {
		var err error
		if limit, err = strconv.Atoi(value); err != nil || limit < 1 || limit > 100 {
			http.Error(w, "limit must be between 1 and 100", http.StatusBadRequest)
			return nil, "", false
		}
	}
	if value := params.Get("pr"); value != "" {
		var err error
		if number, err = strconv.Atoi(value); err != nil || number < 1 {
			http.Error(w, "pr must be a positive number", http.StatusBadRequest)
			return nil, "", false
		}
	}
	cursor, err := decodeBrowseCursor(params.Get("cursor"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return nil, "", false
	}
	identity := caller(r)
	items, err := h.worker.store.browse(r.Context(), browseQuery{
		provider: provider, number: number, before: cursor, limit: limit + 1, allowed: identity.providers,
	})
	if err != nil {
		fail(w, err)
		return nil, "", false
	}
	var next string
	if len(items) > limit {
		last := items[limit-1]
		next = (browseCursor{last.Created, last.ID}).encode()
		items = items[:limit]
	}
	return items, next, true
}

func (h handler) browse(w http.ResponseWriter, r *http.Request) {
	items, next, ok := h.browsePage(w, r)
	if !ok {
		return
	}
	identity := caller(r)
	providers := make([]string, 0, len(h.registry))
	for _, config := range h.registry {
		if identity.permits(config.Provider.GitHub) {
			providers = append(providers, config.Provider.GitHub)
		}
	}
	slices.Sort(providers)
	sendJSON(w, http.StatusOK, struct {
		Items       []migrationSummary `json:"items"`
		Next        string             `json:"next_cursor,omitempty"`
		Providers   []string           `json:"providers"`
		GitHubReady bool               `json:"github_ready"`
		CanWrite    bool               `json:"can_write"`
		Identity    string             `json:"identity"`
	}{items, next, providers, h.worker.github.token != "", identity.canWrite, identity.name})
}
