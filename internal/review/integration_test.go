package review

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"docreview/internal/source"
)

func gitRun(t *testing.T, directory string, args ...string) string {
	t.Helper()
	config := []string{"-C", directory, "-c", "user.name=DocReview fixture", "-c", "user.email=fixture@example.test",
		"-c", "commit.gpgsign=false", "-c", "core.autocrlf=false", "-c", "core.hooksPath=" + filepath.Join(directory, "no-hooks")}
	cmd := exec.CommandContext(t.Context(), "git", append(config, args...)...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

func writeFixture(t *testing.T, root, name string, body []byte) {
	t.Helper()
	destination := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(destination, body, 0644); err != nil {
		t.Fatal(err)
	}
}

func readFixture(t *testing.T, version, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "examples", "demo", version, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestReadPRAndApplyVerifiedPatch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable")
	}
	repo := t.TempDir()
	gitRun(t, repo, "init", "--quiet", "--initial-branch=main")
	for _, name := range []string{"openapi.yaml", "README.md", "docs/registration.md"} {
		writeFixture(t, repo, name, readFixture(t, "base", name))
	}
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-qm", "Initial API and examples")
	fork := gitRun(t, repo, "rev-parse", "HEAD")
	// Main applies an unrelated edit after the PR branch was cut.
	writeFixture(t, repo, "notes.txt", []byte("Unrelated main edit\n"))
	gitRun(t, repo, "add", "notes.txt")
	gitRun(t, repo, "commit", "-qm", "Update release notes on main")
	gitRun(t, repo, "switch", "-qc", "feature", fork)
	writeFixture(t, repo, "openapi.yaml", readFixture(t, "head", "openapi.yaml"))
	gitRun(t, repo, "add", "openapi.yaml")
	gitRun(t, repo, "commit", "-qm", "Require the event contact email")
	writeFixture(t, repo, "README.md", []byte("Uncommitted local changes must not affect PR analysis.\n"))

	ctx := t.Context()
	base, err := source.OpenGit(ctx, repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	head, err := source.OpenGit(ctx, repo, "feature")
	if err != nil {
		t.Fatal(err)
	}
	base, err = base.MergeBase(head)
	if err != nil {
		t.Fatal(err)
	}
	if base.Revision() != fork {
		t.Fatalf("merge base is %s, want %s", base.Revision(), fork)
	}
	opts := Options{Spec: "openapi.yaml", DocRoots: []string{"README.md", "docs"}, Mode: Context}
	report, err := Run(ctx, base, head, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Findings) != 2 || report.Patched != 2 || report.Examples != 3 {
		t.Fatalf("unexpected findings or coverage: %+v", report)
	}
	if report.Findings[0].MatchedBy != "explicit_endpoint" || report.Findings[1].MatchedBy != "section_context" {
		t.Fatalf("unexpected context sources: %+v", report.Findings)
	}
	patch := filepath.Join(t.TempDir(), "suggestions.patch")
	if err := os.WriteFile(patch, []byte(report.Patch), 0644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "restore", "README.md")
	gitRun(t, repo, "apply", "--check", patch)
	gitRun(t, repo, "apply", patch)

	patched, err := source.OpenDirectory(repo)
	if err != nil {
		t.Fatal(err)
	}
	defer patched.Close()
	after, err := Run(ctx, base, patched, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Findings) != 0 || after.Patch != "" {
		t.Fatalf("expected an idempotent repair, got %+v", after)
	}
}

func TestPatchKeepsCRLFAndMissingLastNewline(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("Git unavailable")
	}
	repo := t.TempDir()
	gitRun(t, repo, "init", "--quiet")
	name := "docs/guide with spaces.md"
	example := "{\r\n  \"name\": \"Ada\"\r\n}"
	original := "# Request\r\n\r\n\x60\x60\x60json\r\n" + example + "\r\n\x60\x60\x60"
	replacement := "{\r\n  \"contactEmail\": \"ada@example.test\",\r\n  \"name\": \"Ada\"\r\n}"
	writeFixture(t, repo, name, []byte(original))
	start := strings.Index(original, example)
	diff, err := unifiedPatch(name, original, []edit{{Start: start, End: start + len(example), Replacement: replacement}})
	if err != nil {
		t.Fatal(err)
	}
	patch := filepath.Join(t.TempDir(), "suggestions.patch")
	if err := os.WriteFile(patch, []byte(diff), 0644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repo, "apply", "--check", patch)
	gitRun(t, repo, "apply", patch)
	actual, err := os.ReadFile(filepath.Join(repo, name))
	if err != nil {
		t.Fatal(err)
	}
	if want := strings.Replace(original, example, replacement, 1); string(actual) != want {
		t.Fatalf("unexpected bytes: %q, want %q", actual, want)
	}
}

type testSnapshot map[string]string

func (s testSnapshot) Read(path string) ([]byte, error) {
	return []byte(s[path]), nil
}

func (s testSnapshot) Markdown([]string) ([]string, error) {
	return []string{"docs.md"}, nil
}

func TestCleanResponseIsNotARequest(t *testing.T) {
	before := string(readFixture(t, "base", "openapi.yaml"))
	after := string(readFixture(t, "head", "openapi.yaml"))
	markdown := "## POST /events/spring-demo/registrations\n\n### Response JSON\n\n\x60\x60\x60json\n{\"name\":\"Ada\"}\n\x60\x60\x60\n"
	opts := Options{Spec: "openapi.yaml", DocRoots: []string{"."}, Mode: Context}
	result, err := Run(context.Background(), testSnapshot{"openapi.yaml": before},
		testSnapshot{"openapi.yaml": after, "docs.md": markdown}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.Examples != 0 || len(result.Findings) > 0 {
		t.Fatalf("response should not be analyzed as a request: %+v", result)
	}
}

func TestAmbiguousRenameDoesNotDeleteRequestValue(t *testing.T) {
	spec := func(fields string) string {
		return `{"openapi":"3.1.0","paths":{"/send":{"post":{"requestBody":{"content":{"application/json":{"schema":{"type":"object","properties":` +
			fields + `}}}}}}}}`
	}
	base := spec(`{"event_types":{"type":"string"}}`)
	head := spec(`{"eventTypes":{"type":"string"},"event-types":{"type":"string"}}`)
	doc := "## POST /send request\n\n\x60\x60\x60json\n{\"event_types\":\"invoice.paid\"}\n\x60\x60\x60\n"
	opts := Options{Spec: "openapi.json", DocRoots: []string{"."}, Mode: Links}
	result, err := Run(t.Context(), testSnapshot{"openapi.json": base},
		testSnapshot{"openapi.json": head, "docs.md": doc}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Findings) != 1 || result.Findings[0].Repair != "manual_review" ||
		len(result.Findings[0].Changes) != 1 || result.Findings[0].Changes[0].Kind != "possible_rename" || result.Patch != "" {
		t.Fatalf("ambiguous rename must be visible and left for review: %+v", result)
	}
}
