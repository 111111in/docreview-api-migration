package migration

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"docreview/internal/review"
)

func TestWorkspaceBrowseLocal(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	testWorkspaceBrowse(t, store, store)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	items, err := reopened.browse(t.Context(), browseQuery{provider: "example/api", number: 7, limit: 3})
	if err != nil || len(items) != 2 {
		t.Fatalf("reopened state: %+v %v", items, err)
	}
	var ready int
	for _, item := range items {
		ready += item.Jobs[Ready]
	}
	if ready != 1 {
		t.Fatalf("reopened state lost the updated status: %+v", items)
	}
}

func TestPostgresWorkspaceBrowse(t *testing.T) {
	_, first, second := postgresTestStores(t)
	testWorkspaceBrowse(t, first, second)
}

func TestPostgresSnapshotLimitAppliesOnlyToSelectedPayload(t *testing.T) {
	_, store, _ := postgresTestStores(t)
	pull, config := postgresFixture(7)
	id, _, err := store.enqueue(pull, config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(t.Context(), `UPDATE docreview_migrations SET document =
		jsonb_set(document, '{jobs,0,report}', to_jsonb(repeat('x', $2::integer))) WHERE id = $1`, id, maxSnapshotRead+1); err != nil {
		t.Fatal(err)
	}
	identity := principal{name: "reader", providers: []string{"example/api"}}
	metadata, err := store.readScoped(t.Context(), id, identity, readMetadata, "")
	if err != nil || !metadata.Jobs[0].reportPresent || len(metadata.Jobs[0].Report) != 0 {
		t.Fatalf("the report size must not affect metadata reads: %v", err)
	}
	if _, err := store.readScoped(t.Context(), id, identity, readReport, "client"); !errors.Is(err, errSnapshotTooLarge) {
		t.Fatalf("oversized report should be rejected before transfer: %v", err)
	}
}

func TestLocalScopedReadChecksIndexBeforeReadingSnapshot(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	pull, config := postgresFixture(7)
	id, _, err := store.enqueue(pull, config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store.dir, id+".json"), []byte("invalid JSON"), 0600); err != nil {
		t.Fatal(err)
	}
	identity := principal{name: "viewer", providers: []string{"example/other"}}
	if _, err := store.readScoped(t.Context(), id, identity, readMetadata, ""); !errors.Is(err, errNotFound) {
		t.Fatalf("expected denial before decoding the inaccessible snapshot: %v", err)
	}
	if err := os.Truncate(filepath.Join(store.dir, id+".json"), maxSnapshotRead+1); err != nil {
		t.Fatal(err)
	}
	if _, err := store.readScoped(t.Context(), id, principal{name: "viewer", providers: []string{"example/api"}}, readMetadata, ""); !errors.Is(err, errSnapshotTooLarge) {
		t.Fatalf("expected oversized file to be rejected before decoding: %v", err)
	}
}

func TestWorkspaceReadBudgetStopsBeforeStorage(t *testing.T) {
	h := handler{access: LocalAccess("reviewer"), readBudget: &requestBudget{concurrent: 2, concurrentPerActor: 1}}
	if !h.readBudget.acquire(httptest.NewRecorder(), "local-reviewer", time.Now()) {
		t.Fatal("failed to reserve the reader slot")
	}
	defer h.readBudget.release("local-reviewer")
	response := workspaceRequest(h.reviewer(func(w http.ResponseWriter, r *http.Request) {
		t.Error("read handler ran before it acquired a budget slot")
	}), http.MethodGet, "/migrations", "", true)
	if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") == "" {
		t.Fatalf("expected read limit with retry interval, got %d", response.Code)
	}
}

func testWorkspaceBrowse(t *testing.T, writer, reader StateStore) {
	t.Helper()
	pull, config := postgresFixture(7)
	ids := []string{}
	for _, head := range []string{strings.Repeat("a", 40), strings.Repeat("b", 40)} {
		pull.Head = head
		id, _, err := writer.enqueue(pull, config)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := writer.edit(ids[1], "client", func(job *Job) error {
		job.transition(Ready, "")
		job.Report = json.RawMessage(`{"internal_evidence_marker":true}`)
		job.Patch = "fixture patch"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	identity := principal{name: "reader", providers: []string{"example/api"}}
	metadata, err := reader.readScoped(t.Context(), ids[1], identity, readMetadata, "")
	if err != nil || !metadata.Jobs[0].patchPresent || !metadata.Jobs[0].reportPresent || metadata.Jobs[0].Patch != "" || len(metadata.Jobs[0].Report) != 0 {
		t.Fatalf("metadata should expose artifact availability without their payloads: %+v %v", metadata, err)
	}
	selected, err := reader.readScoped(t.Context(), ids[1], identity, readPatch, "client")
	if err != nil || selected.Jobs[0].Patch != "fixture patch" || len(selected.Jobs[0].Report) != 0 {
		t.Fatalf("patch read should return only the requested artifact: %+v %v", selected, err)
	}
	pull.Repository = "example/other"
	if _, _, err := writer.enqueue(pull, config); err != nil {
		t.Fatal(err)
	}
	pull.Repository, pull.Number = "example/api", 8
	if _, _, err := writer.enqueue(pull, config); err != nil {
		t.Fatal(err)
	}

	handler := NewHandler(config, NewWorker(reader, review.Options{}, ""), "webhook", "reviewer")
	path := "/workspace/migrations?provider=EXAMPLE%2FAPI&pr=7&limit=1"
	if response := workspaceRequest(handler, "GET", path, "", false); response.Code != 401 {
		t.Fatalf("unauthorized list: %d", response.Code)
	}
	archived := []migrationSummary{}
	for i := range 2 {
		response := workspaceRequest(handler, "GET", path, "", true)
		var page struct {
			Items []migrationSummary `json:"items"`
			Next  string             `json:"next_cursor"`
		}
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &page) != nil ||
			len(page.Items) != 1 || strings.Contains(response.Body.String(), "internal_evidence_marker") {
			t.Fatalf("page %d: %d %s", i, response.Code, response.Body.String())
		}
		archived = append(archived, page.Items[0])
		if (i == 0) != (page.Next != "") {
			t.Fatalf("incorrect cursor on page %d: %q", i, page.Next)
		}
		path += "&cursor=" + url.QueryEscape(page.Next)
	}
	if archived[0].ID == archived[1].ID || archived[0].Created.Before(archived[1].Created) ||
		archived[0].Jobs[Ready]+archived[1].Jobs[Ready] != 1 {
		t.Fatalf("incorrect stable order or counts: %+v", archived)
	}
	for _, query := range []string{"cursor=broken", "pr=0", "limit=101"} {
		if response := workspaceRequest(handler, "GET", "/workspace/migrations?"+query, "", true); response.Code != 400 {
			t.Fatalf("invalid query %q: %d", query, response.Code)
		}
	}
	scopeToken := strings.Repeat("s", 40)
	registry := Registry{config.Provider.GitHub: config, "example/other": {Provider: Provider{GitHub: "example/other"}}}
	access := Access{entries: []accessEntry{{principal: principal{name: "alice", providers: []string{"example/api"}},
		hash: sha256.Sum256([]byte(scopeToken))}}}
	scoped := NewAccessHandler(registry, NewWorker(reader, review.Options{}, ""), "webhook", access)
	response := tokenRequest(scoped, "GET", "/workspace/migrations", "", scopeToken)
	if response.Code != 200 || strings.Contains(response.Body.String(), "example/other") {
		t.Fatalf("workspace exposes ungranted upstream: %d %s", response.Code, response.Body.String())
	}
	response = tokenRequest(scoped, "GET", "/migrations", "", scopeToken)
	pull.Repository, pull.Number = "example/other", 7
	if response.Code != 200 || strings.Contains(response.Body.String(), pull.id()) {
		t.Fatalf("legacy list exposes ungranted upstream: %d %s", response.Code, response.Body.String())
	}
	legacyPath := "/migrations?pr=7&limit=1"
	for i := range 2 {
		response := tokenRequest(scoped, "GET", legacyPath, "", scopeToken)
		var page []string
		if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &page) != nil ||
			len(page) != 1 || page[0] != archived[i].ID {
			t.Fatalf("unexpected legacy page %d: %d %s", i, response.Code, response.Body.String())
		}
		link := response.Header().Get("Link")
		if i == 0 {
			path, found := strings.CutSuffix(strings.TrimPrefix(link, "<"), `>; rel="next"`)
			if !found || !strings.HasPrefix(path, "/migrations?") {
				t.Fatalf("missing legacy next page: %q", link)
			}
			legacyPath = path
		} else if link != "" {
			t.Fatalf("last page has next link: %q", link)
		}
	}
	if postgres, ok := writer.(*PostgresStore); ok {
		if _, err := postgres.db.ExecContext(t.Context(), `UPDATE docreview_migrations SET document = 'false'::jsonb WHERE id = $1`, pull.id()); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{"/migrations/" + pull.id(), "/migrations/" + pull.id() + "/evidence"} {
		if got := tokenRequest(scoped, "GET", path, "", scopeToken).Code; got != 404 {
			t.Fatalf("identity read ungranted repository: %d", got)
		}
	}
	if got := tokenRequest(scoped, "POST", "/migrations/"+ids[1]+"/jobs/client/approve", "{}", scopeToken).Code; got != 403 {
		t.Fatalf("viewer was allowed to approve: %d", got)
	}
}

func TestWorkspaceIntakeAndEvidence(t *testing.T) {
	store, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	snapshot, config := postgresFixture(7)
	const patch = "--- a/client.go\n+++ b/client.go\n"
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(patch)))
	var calls atomic.Int32
	github := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/repos/example/api/pulls/7" || r.Header.Get("Authorization") != "Bearer github-token" {
			t.Errorf("incorrect GitHub lookup: %s", r.URL.Path)
		}
		sendJSON(w, 200, githubPull{State: "open", Base: githubRef{SHA: snapshot.Base}, Head: githubRef{SHA: snapshot.Head}})
	}))
	defer github.Close()
	worker := NewWorker(store, review.Options{}, "github-token")
	worker.github.endpoint = github.URL
	handler := NewHandler(config, worker, "webhook", "reviewer")
	for _, name := range []string{"/", "/console/app.js", "/console/app.css"} {
		response := workspaceRequest(handler, "GET", name, "", false)
		if response.Code != 200 || response.Header().Get("Content-Security-Policy") == "" {
			t.Fatalf("console asset %q: %d", name, response.Code)
		}
	}
	body := `{"repository":"EXAMPLE/API","number":7}`
	for _, request := range []struct {
		body string
		auth bool
		want int
	}{
		{body, false, 401},
		{`{"repository":"unknown/api","number":7}`, true, 404},
		{`{"repository":"example/api","number":7,"head":"unverified"}`, true, 400},
		{body, true, 202},
		{body, true, 200},
	} {
		response := workspaceRequest(handler, "POST", "/migrations", request.body, request.auth)
		if response.Code != request.want {
			t.Fatalf("intake: wanted %d, got %d %s", request.want, response.Code, response.Body.String())
		}
		if response.Code < 300 && response.Header().Get("Location") != "/migrations/"+snapshot.id() {
			t.Fatalf("did not use GitHub snapshot: %s", response.Header().Get("Location"))
		}
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("unexpected GitHub lookup count: %d", n)
	}

	if err := store.edit(snapshot.id(), "client", func(job *Job) error {
		job.Revision, job.Tree, job.Patch, job.PatchSHA = snapshot.Head, snapshot.Base, patch, hash
		job.Report = json.RawMessage(`{"findings":[]}`)
		job.transition(Ready, "")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	reviewer := strings.Repeat("r", 40)
	scoped := NewAccessHandler(Registry{config.Provider.GitHub: config}, worker, "webhook", Access{
		entries: []accessEntry{{principal: principal{name: "bob", canWrite: true, providers: []string{config.Provider.GitHub}},
			hash: sha256.Sum256([]byte(reviewer))}},
	})
	approval := fmt.Sprintf(`{"revision":%q,"patch_sha256":%q}`, snapshot.Head, hash)
	if got := tokenRequest(scoped, "POST", "/migrations/"+snapshot.id()+"/jobs/client/approve", approval, reviewer).Code; got != 202 {
		t.Fatalf("scoped reviewer could not approve: %d", got)
	}
	route := "/migrations/" + snapshot.id() + "/evidence"
	if response := workspaceRequest(handler, "GET", route, "", false); response.Code != 401 {
		t.Fatalf("evidence without authorization: %d", response.Code)
	}
	response := workspaceRequest(handler, "GET", route, "", true)
	if response.Code != 200 || response.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("evidence: %d %s", response.Code, response.Header())
	}
	archive, err := zip.NewReader(bytes.NewReader(response.Body.Bytes()), int64(response.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, item := range archive.File {
		file, err := item.Open()
		if err != nil {
			t.Fatal(err)
		}
		files[item.Name], err = io.ReadAll(file)
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	var manifest evidenceManifest
	if err := json.Unmarshal(files["manifest.json"], &manifest); err != nil {
		t.Fatal(err)
	}
	if len(files) != 3 || manifest.Version != 1 || manifest.Pull != snapshot || len(manifest.Jobs) != 1 {
		t.Fatalf("unexpected archive: %+v", manifest)
	}
	job := manifest.Jobs[0]
	if job.Patch == nil || job.Report == nil || len(job.Audit) < 2 || job.Patch.SHA256 != hash ||
		job.Audit[len(job.Audit)-1].Actor != "bob" {
		t.Fatalf("missing evidence: %+v", job)
	}
	for _, entry := range []*evidenceFile{job.Patch, job.Report} {
		if data, ok := files[entry.Path]; !ok || fmt.Sprintf("%x", sha256.Sum256(data)) != entry.SHA256 {
			t.Fatalf("archive checksum mismatch for %q", entry.Path)
		}
	}
	if bytes.Contains(files["manifest.json"], []byte(config.Consumers[0].Hosts[0])) {
		t.Fatal("manifest leaked target configuration")
	}
}

func TestWorkspaceCursorBreaksTimestampTies(t *testing.T) {
	ids := []string{strings.Repeat("c", 64), strings.Repeat("b", 64), strings.Repeat("a", 64)}
	at := time.Now().UTC()
	store := &Store{summaries: make(map[string]migrationSummary)}
	for _, id := range ids {
		store.summaries[id] = migrationSummary{ID: id, Created: at}
		store.newest = append(store.newest, browseCursor{at, id})
	}
	cursor, err := decodeBrowseCursor((browseCursor{at: at, id: ids[0]}).encode())
	if err != nil {
		t.Fatal(err)
	}
	items, err := store.browse(t.Context(), browseQuery{before: cursor, limit: 1})
	if err != nil || len(items) != 1 || items[0].ID != ids[1] {
		t.Fatalf("timestamp tie handling: %+v %v", items, err)
	}
}

func workspaceRequest(handler http.Handler, method, path, body string, authorized bool) *httptest.ResponseRecorder {
	token := ""
	if authorized {
		token = "reviewer"
	}
	return tokenRequest(handler, method, path, body, token)
}

func tokenRequest(handler http.Handler, method, path, body, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
