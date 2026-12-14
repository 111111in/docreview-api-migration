package migration

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

type Access struct {
	entries []accessEntry
}

type accessEntry struct {
	principal
	hash [sha256.Size]byte
}

type principal struct {
	name      string
	canWrite  bool
	providers []string
}

func (p principal) permits(repo string) bool {
	return p.name != "" && (p.providers == nil || slices.Contains(p.providers, strings.ToLower(repo)))
}

func LocalAccess(token string) Access {
	return Access{entries: []accessEntry{{principal: principal{name: "local-reviewer", canWrite: true}, hash: sha256.Sum256([]byte(token))}}}
}

func (a Access) SharesToken(secret string) bool {
	digest := sha256.Sum256([]byte(secret))
	for _, entry := range a.entries {
		if subtle.ConstantTimeCompare(digest[:], entry.hash[:]) == 1 {
			return true
		}
	}
	return false
}

func LoadAccess(filename string, registry Registry) (Access, error) {
	var config struct {
		Users []struct {
			Name      string   `json:"name"`
			TokenHash string   `json:"token_sha256"`
			Role      string   `json:"role"`
			Providers []string `json:"providers"`
		} `json:"users"`
	}
	if _, err := readConfig(filename, &config); err != nil {
		return Access{}, fmt.Errorf("load workspace access: %w", err)
	}
	if len(config.Users) == 0 || len(config.Users) > 256 {
		return Access{}, fmt.Errorf("configure between 1 and 256 workspace identities")
	}
	var access Access
	names, tokens := map[string]bool{}, map[[sha256.Size]byte]bool{}
	for _, user := range config.Users {
		var entry accessEntry
		if !namePattern.MatchString(user.Name) || names[strings.ToLower(user.Name)] || !idPattern.MatchString(user.TokenHash) ||
			(user.Role != "viewer" && user.Role != "reviewer") || len(user.Providers) == 0 {
			return Access{}, fmt.Errorf("invalid workspace identity %q: name, unique token hash, role and providers are required", user.Name)
		}
		hex.Decode(entry.hash[:], []byte(user.TokenHash))
		if tokens[entry.hash] {
			return Access{}, fmt.Errorf("duplicate token hash for workspace identity %q", user.Name)
		}
		names[strings.ToLower(user.Name)], tokens[entry.hash] = true, true
		entry.name, entry.canWrite = user.Name, user.Role == "reviewer"
		for _, provider := range user.Providers {
			key := strings.ToLower(provider)
			if _, found := registry[key]; !found || slices.Contains(entry.providers, key) {
				return Access{}, fmt.Errorf("invalid or duplicate upstream %q for workspace identity %q", provider, user.Name)
			}
			entry.providers = append(entry.providers, key)
		}
		access.entries = append(access.entries, entry)
	}
	return access, nil
}

type accessContextKey struct{}

func caller(r *http.Request) principal {
	p, _ := r.Context().Value(accessContextKey{}).(principal)
	return p
}

func (h handler) reviewer(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token == "" || len(token) > 512 {
			http.Error(w, "reviewer authorization required", http.StatusUnauthorized)
			return
		}
		digest := sha256.Sum256([]byte(token))
		var p principal
		for _, entry := range h.access.entries {
			if subtle.ConstantTimeCompare(digest[:], entry.hash[:]) == 1 &&
				(entry.providers == nil || len(token) >= 32) {
				p = entry.principal
			}
		}
		if p.name == "" {
			http.Error(w, "reviewer authorization required", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !p.canWrite {
			http.Error(w, "workspace identity is read-only", http.StatusForbidden)
			return
		}
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && h.readBudget != nil {
			if !h.readBudget.acquire(w, p.name, time.Now()) {
				return
			}
			defer h.readBudget.release(p.name)
		}
		next(w, r.WithContext(context.WithValue(r.Context(), accessContextKey{}, p)))
	}
}

func (h handler) migration(r *http.Request, view snapshotRead) (*Migration, error) {
	identity := caller(r)
	m, err := h.worker.store.readScoped(r.Context(), r.PathValue("id"), identity, view, r.PathValue("job"))
	if err != nil {
		return nil, err
	}
	if !identity.permits(m.Pull.Repository) {
		return nil, errNotFound
	}
	return m, nil
}
