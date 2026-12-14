package migration

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"docreview/internal/contract"
	"docreview/internal/impact"
	"docreview/internal/patch"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestGitHubDraftRecoversLostResponse(t *testing.T) {
	verifyDraftRecovery(t, nil, nil)
}

func TestPostgresDraftHandoffReusesPublication(t *testing.T) {
	_, first, second := postgresTestStores(t)
	verifyDraftRecovery(t, first, second)
}

func verifyDraftRecovery(t *testing.T, first, second *PostgresStore) {
	t.Helper()
	ctx := t.Context()
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "request.go"), []byte("package client\n"), 0600); err != nil {
		t.Fatal(err)
	}
	initRepo(t, repo)
	revision := runGit(t, repo, "", "rev-parse", "HEAD")
	diff, err := patch.Unified("request.go", "package client\n", "package client\n\nconst migrated = true\n")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := verifyPatch(ctx, repo, revision, diff, true)
	if err != nil || len(tree.Files) != 1 {
		t.Fatalf("prepare patched tree: %+v %v", tree, err)
	}
	m := &Migration{Pull: Pull{Repository: "demo/provider", Number: 1, Base: strings.Repeat("b", 40), Head: strings.Repeat("d", 40)}}
	m.ID = m.Pull.id()
	sum := sha256.Sum256([]byte(diff))
	job := &Job{Name: "client", Revision: revision, Patch: diff, PatchSHA: hex.EncodeToString(sum[:]), Tree: tree.Head,
		Target: &Consumer{GitHub: "demo/client", Branch: "main", Consumer: impact.Consumer{Repo: repo}}}
	job.Report, err = json.Marshal(impact.Report{Consumers: []impact.ConsumerReport{{Findings: []impact.Finding{
		{File: "request.go", Line: 3, Operation: "POST /events", Changes: []contract.Change{{Field: "event_types", Replacement: "eventTypes"}}},
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	url := "https://github.com/demo/client/pull/17"
	var branch, prBody string
	var createBranch, createPull int
	stale, superseded, dropList, mismatched := true, true, false, false
	g := newGitHub("test-token")
	g.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Fatal("GitHub request missing authorization")
		}
		answer := func(status int, body any) (*http.Response, error) {
			data, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
		}
		read := func(out any) {
			if err := json.NewDecoder(r.Body).Decode(out); err != nil {
				t.Fatal(err)
			}
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /repos/demo/client/pulls":
			if dropList {
				dropList = false
				return nil, errors.New("temporary disconnect after creation")
			}
			if createPull == 0 {
				return answer(http.StatusOK, []githubPull{})
			}
			if r.URL.Query().Get("head") != "demo:"+branch || r.URL.Query().Get("state") != "all" {
				t.Fatalf("unexpected lookup %s", r.URL)
			}
			return answer(http.StatusOK, []githubPull{{Head: githubRef{Ref: branch, SHA: commit}, Base: githubRef{Ref: "main"}, URL: url, Body: prBody}})
		case "GET /repos/demo/client/git/commits/" + commit:
			currentTree := tree.Head
			if mismatched {
				currentTree = tree.Base
			}
			return answer(http.StatusOK, map[string]any{"tree": githubRef{SHA: currentTree}, "parents": []githubRef{{SHA: revision}}})
		case "GET /repos/demo/provider/pulls/1":
			head := m.Pull.Head
			if superseded {
				head = strings.Repeat("e", 40)
			}
			return answer(http.StatusOK, githubPull{State: "open", Head: githubRef{SHA: head}, Base: githubRef{SHA: m.Pull.Base}})
		case "GET /repos/demo/client/git/ref/heads/main":
			sha := revision
			if stale {
				sha = strings.Repeat("f", 40)
			}
			return answer(http.StatusOK, map[string]githubRef{"object": {SHA: sha}})
		case "POST /repos/demo/client/git/trees":
			var request struct {
				Base  string     `json:"base_tree"`
				Files []treeFile `json:"tree"`
			}
			read(&request)
			if request.Base != tree.Base || len(request.Files) != 1 || request.Files[0] != tree.Files[0] {
				t.Fatalf("incorrect Git tree payload %+v", request)
			}
			return answer(http.StatusCreated, githubRef{SHA: tree.Head})
		case "POST /repos/demo/client/git/commits":
			var request struct {
				Tree    string
				Parents []string
			}
			read(&request)
			if request.Tree != tree.Head || len(request.Parents) != 1 || request.Parents[0] != revision {
				t.Fatalf("incorrect commit payload %+v", request)
			}
			return answer(http.StatusCreated, githubRef{SHA: commit})
		case "POST /repos/demo/client/git/refs":
			var ref githubRef
			read(&ref)
			branch = strings.TrimPrefix(ref.Ref, "refs/heads/")
			if !strings.HasPrefix(branch, "docreview/"+m.ID) || ref.SHA != commit {
				t.Fatalf("incorrect branch %+v", ref)
			}
			createBranch++
			return answer(http.StatusCreated, map[string]githubRef{"object": ref})
		case "POST /repos/demo/client/pulls":
			var request struct {
				Head, Base, Body string
				Draft            bool
			}
			read(&request)
			if request.Head != branch || request.Base != "main" || !request.Draft || !strings.Contains(request.Body, job.PatchSHA) ||
				!strings.Contains(request.Body, "/blob/"+revision+"/request.go#L3") || !strings.Contains(request.Body, "eventTypes") {
				t.Fatalf("incorrect draft payload %+v", request)
			}
			prBody, dropList = request.Body, true
			createPull++
			return nil, errors.New("draft created but response lost")
		default:
			if strings.HasPrefix(r.URL.Path, "/repos/demo/client/git/ref/heads/docreview/") {
				return answer(http.StatusNotFound, nil)
			}
			t.Fatalf("unexpected GitHub call %s %s", r.Method, r.URL)
			return nil, nil
		}
	})
	if _, err := g.draft(ctx, m, job); !errors.Is(err, errSuperseded) {
		t.Fatalf("superseded PR was not detected: %v", err)
	}
	superseded = false
	if _, err := g.draft(ctx, m, job); !errors.Is(err, errStale) {
		t.Fatalf("stale downstream was not detected: %v", err)
	}
	if createBranch != 0 || createPull != 0 {
		t.Fatal("published stale migration")
	}
	stale = false
	if first != nil {
		first.leaseFor = 2 * time.Second
		job.transition(PublishQueued, "approved")
		m.Created, m.Jobs = time.Now().UTC(), []Job{*job}
		if inserted, err := first.insert(m); err != nil || !inserted {
			t.Fatalf("persist approval: %t %v", inserted, err)
		}
		var err error
		m, job, err = first.claim()
		if err != nil || job == nil || job.Status != Publishing {
			t.Fatalf("first publication claim: %+v %v", job, err)
		}
	}
	if _, err := g.draft(ctx, m, job); err == nil {
		t.Fatal("expected unrecoverable response loss on first attempt")
	}
	if second != nil {
		job = waitForPostgresJob(t, second)
		if job.Status != Publishing || job.PublishAttempts != 2 {
			t.Fatalf("second publication claim: %+v", job)
		}
	}
	if result, err := g.draft(ctx, m, job); err != nil || result != url {
		t.Fatalf("recover existing draft: %s %v", result, err)
	}
	if job.DraftRevision != commit {
		t.Fatal("recovered draft did not record its verified commit")
	}
	mismatched = true
	if _, err := g.draft(ctx, m, job); !errors.Is(err, errConflict) {
		t.Fatalf("changed draft was treated as the approved publication: %v", err)
	}
	if createBranch != 1 || createPull != 1 {
		t.Fatalf("duplicate publication: %d branches, %d PRs", createBranch, createPull)
	}
	if second != nil {
		if err := second.editClaimed(m.ID, job, func(stored *Job) error {
			stored.DraftURL = url
			stored.DraftRevision = job.DraftRevision
			stored.transition(Published, url)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		persisted, err := first.get(m.ID)
		if err != nil || persisted.Jobs[0].DraftURL != url || persisted.Jobs[0].Status != Published {
			t.Fatalf("draft recovery was not persisted: %+v %v", persisted, err)
		}
	}
}
