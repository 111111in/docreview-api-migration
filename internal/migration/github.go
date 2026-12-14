package migration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"docreview/internal/impact"
)

var (
	errStale      = errors.New("downstream branch changed; reanalyze and approve a new patch")
	errSuperseded = errors.New("upstream PR was closed or its commits changed")
)

type github struct {
	endpoint      string
	token         string
	client        *http.Client
	budget        lookupBudget
	checkLookups  checkLookups
	operatorSlots chan struct{}
}

func newGitHub(token string) *github {
	client := &http.Client{Timeout: 30 * time.Second}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &github{endpoint: "https://api.github.com", token: token, client: client, operatorSlots: make(chan struct{}, 4)}
}

type githubError struct {
	code  int
	route string
}

func (e *githubError) Error() string {
	return fmt.Sprintf("GitHub %s returned HTTP %d", e.route, e.code)
}

func hasStatus(err error, code int) bool {
	var status *githubError
	return errors.As(err, &status) && status.code == code
}

func (g *github) call(ctx context.Context, method, route string, in, out any) error {
	if operator, ok := ctx.Value(operatorKey{}).(string); ok {
		select {
		case g.operatorSlots <- struct{}{}:
			defer func() { <-g.operatorSlots }()
		case <-ctx.Done():
			return ctx.Err()
		default:
			return errLookupLimited
		}
		if !g.budget.allow(operator, time.Now()) {
			return errLookupLimited
		}
	}
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.endpoint+route, body)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if g.token != "" {
		req.Header.Set("Authorization", "Bearer "+g.token)
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return &githubError{code: res.StatusCode, route: method + " " + route}
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(out)
}

type githubRef struct {
	SHA string `json:"sha"`
	Ref string `json:"ref"`
}

type githubPull struct {
	State  string    `json:"state"`
	Draft  bool      `json:"draft"`
	Merged bool      `json:"merged"`
	Head   githubRef `json:"head"`
	Base   githubRef `json:"base"`
	URL    string    `json:"html_url"`
	Body   string    `json:"body"`
}

func (g *github) currentPull(ctx context.Context, pull Pull) (githubPull, error) {
	var upstream githubPull
	route := fmt.Sprintf("/repos/%s/pulls/%d", pull.Repository, pull.Number)
	err := g.call(ctx, http.MethodGet, route, nil, &upstream)
	return upstream, err
}

func (g *github) checkCurrent(ctx context.Context, m *Migration, job *Job, repo string) error {
	upstream, err := g.currentPull(ctx, m.Pull)
	if err != nil {
		return err
	}
	if upstream.State != "open" || upstream.Head.SHA != m.Pull.Head || upstream.Base.SHA != m.Pull.Base {
		return errSuperseded
	}
	revision, err := g.branchRevision(ctx, repo, job.Target.Branch)
	if err != nil {
		return err
	}
	if revision != job.Revision {
		return errStale
	}
	return nil
}

func (g *github) branchRevision(ctx context.Context, repo, branch string) (string, error) {
	parts := strings.Split(branch, "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	var ref struct{ Object githubRef }
	if err := g.call(ctx, http.MethodGet, repo+"/git/ref/heads/"+strings.Join(parts, "/"), nil, &ref); err != nil {
		return "", err
	}
	if !shaPattern.MatchString(ref.Object.SHA) {
		return "", fmt.Errorf("GitHub returned an invalid branch revision")
	}
	return ref.Object.SHA, nil
}

func (g *github) findDraft(ctx context.Context, repo, owner, branch, base, marker string, job *Job) (string, error) {
	query := url.Values{"state": {"all"}, "head": {owner + ":" + branch}, "per_page": {"100"}}
	var existing []githubPull
	if err := g.call(ctx, http.MethodGet, repo+"/pulls?"+query.Encode(), nil, &existing); err != nil {
		return "", err
	}
	for _, pull := range existing {
		if pull.Head.Ref == branch && pull.Base.Ref == base && pull.URL != "" && strings.Contains(pull.Body, marker) {
			if pull.State == "closed" && !pull.Merged {
				return "", fmt.Errorf("approved draft was closed without merging: %w", errConflict)
			}
			if err := g.verifyDraftHead(ctx, repo, pull.Head.SHA, job); err != nil {
				return "", err
			}
			job.DraftRevision = pull.Head.SHA
			return pull.URL, nil
		}
	}
	if len(existing) > 0 {
		return "", fmt.Errorf("the migration branch already has an unrelated pull request")
	}
	return "", nil
}

func (g *github) verifyDraftHead(ctx context.Context, repo, head string, job *Job) error {
	mismatch := fmt.Errorf("draft head no longer matches the approved tree and parent: %w", errConflict)
	if !shaPattern.MatchString(head) || !shaPattern.MatchString(job.Tree) || !shaPattern.MatchString(job.Revision) ||
		job.DraftRevision != "" && head != job.DraftRevision {
		return mismatch
	}
	var commit struct {
		Tree    githubRef
		Parents []githubRef
	}
	if err := g.call(ctx, http.MethodGet, repo+"/git/commits/"+head, nil, &commit); err != nil {
		return err
	}
	if commit.Tree.SHA != job.Tree || len(commit.Parents) != 1 || commit.Parents[0].SHA != job.Revision {
		return mismatch
	}
	return nil
}

func (g *github) draft(ctx context.Context, m *Migration, j *Job) (string, error) {
	if j.Target == nil || !validSlug(j.Target.GitHub) || !idPattern.MatchString(j.PatchSHA) ||
		!shaPattern.MatchString(j.Revision) {
		return "", fmt.Errorf("draft target or approval is incomplete")
	}
	repo := "/repos/" + j.Target.GitHub
	owner, _, _ := strings.Cut(j.Target.GitHub, "/")
	branch := "docreview/" + m.ID + "-" + j.Name + "-" + j.Revision[:12] + "-" + j.PatchSHA[:12]
	marker := "<!-- docreview:" + m.ID + ":" + j.Name + ":" + j.Revision + ":" + j.PatchSHA + " -->"
	base := j.Target.Branch
	find := func() (string, error) { return g.findDraft(ctx, repo, owner, branch, base, marker, j) }
	if existing, err := find(); err != nil || existing != "" {
		return existing, err
	}
	if err := g.checkCurrent(ctx, m, j, repo); err != nil {
		return "", err
	}
	tree, err := verifyPatch(ctx, j.Target.Repo, j.Revision, j.Patch, true)
	if err != nil {
		return "", err
	}
	if tree.Head != j.Tree {
		return "", fmt.Errorf("verified tree differs from approved tree")
	}
	if err := g.ensureBranch(ctx, repo, branch, marker, j.Revision, tree); err != nil {
		return "", err
	}
	if err := g.checkCurrent(ctx, m, j, repo); err != nil {
		return "", err
	}
	body := fmt.Sprintf("Upstream: https://github.com/%s/pull/%d\n\n"+
		"Upstream base: `%s`\n\nUpstream head: `%s`\n\n"+
		"Downstream base: `%s`\n\nVerified patch SHA-256: `%s`\n\n"+
		"%sRun the downstream test suite before merging.\n\n%s",
		m.Pull.Repository, m.Pull.Number, m.Pull.Base, m.Pull.Head, j.Revision, j.PatchSHA, draftEvidence(j), marker)
	input := map[string]any{
		"title": fmt.Sprintf("Migrate API changes from %s#%d", m.Pull.Repository, m.Pull.Number),
		"head":  branch, "base": base, "draft": true, "body": body,
	}
	var result githubPull
	if err := g.call(ctx, http.MethodPost, repo+"/pulls", input, &result); err != nil {
		if existing, lookupErr := find(); lookupErr == nil && existing != "" {
			return existing, nil
		}
		return "", err
	}
	if result.URL == "" {
		return "", fmt.Errorf("GitHub returned no draft URL")
	}
	if result.Head.Ref != branch || result.Base.Ref != base {
		return "", fmt.Errorf("GitHub draft does not match the registered branches: %w", errConflict)
	}
	if err := g.verifyDraftHead(ctx, repo, result.Head.SHA, j); err != nil {
		return "", err
	}
	j.DraftRevision = result.Head.SHA
	return result.URL, nil
}

func draftEvidence(j *Job) string {
	var report impact.Report
	if err := json.Unmarshal(j.Report, &report); err != nil || len(report.Consumers) != 1 {
		return ""
	}
	findings := report.Consumers[0].Findings
	if len(findings) == 0 {
		return ""
	}
	var summary strings.Builder
	summary.WriteString("### Affected requests\n\n")
	for _, finding := range findings[:min(len(findings), 20)] {
		link := url.URL{Scheme: "https", Host: "github.com",
			Path:     "/" + j.Target.GitHub + "/blob/" + j.Revision + "/" + finding.File,
			Fragment: fmt.Sprintf("L%d", finding.Line)}
		fmt.Fprintf(&summary, "- [Source line](<%s>) · <code>%s</code>", link.String(), html.EscapeString(finding.Operation))
		for _, change := range finding.Changes {
			fmt.Fprintf(&summary, " · <code>%s</code>", html.EscapeString(change.Field))
			if change.Replacement != "" {
				fmt.Fprintf(&summary, " → <code>%s</code>", html.EscapeString(change.Replacement))
			}
		}
		summary.WriteByte('\n')
	}
	if len(findings) > 20 {
		fmt.Fprintf(&summary, "\n%d additional findings in the migration report.\n", len(findings)-20)
	}
	summary.WriteByte('\n')
	return summary.String()
}

func (g *github) ensureBranch(ctx context.Context, repo, branch, marker, parent string, tree patchedTree) error {
	var ref struct{ Object githubRef }
	route := repo + "/git/ref/heads/" + branch
	err := g.call(ctx, http.MethodGet, route, nil, &ref)
	if hasStatus(err, http.StatusNotFound) {
		var result githubRef
		if err := g.call(ctx, http.MethodPost, repo+"/git/trees",
			map[string]any{"base_tree": tree.Base, "tree": tree.Files}, &result); err != nil {
			return err
		}
		if result.SHA != tree.Head {
			return fmt.Errorf("GitHub tree differs from verified tree")
		}
		var commit githubRef
		if err := g.call(ctx, http.MethodPost, repo+"/git/commits", map[string]any{
			"tree": result.SHA, "parents": []string{parent},
			"message": "Apply verified API migration\n\n" + marker,
		}, &commit); err != nil {
			return err
		}
		if !shaPattern.MatchString(commit.SHA) {
			return fmt.Errorf("GitHub returned an invalid commit SHA")
		}
		input := map[string]string{"ref": "refs/heads/" + branch, "sha": commit.SHA}
		if err := g.call(ctx, http.MethodPost, repo+"/git/refs", input, &ref); err == nil {
			return nil
		} else if lookupErr := g.call(ctx, http.MethodGet, route, nil, &ref); lookupErr != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if !shaPattern.MatchString(ref.Object.SHA) {
		return fmt.Errorf("GitHub returned an invalid branch commit SHA")
	}
	var existing struct {
		Tree    githubRef
		Parents []githubRef
		Message string
	}
	if err := g.call(ctx, http.MethodGet, repo+"/git/commits/"+ref.Object.SHA, nil, &existing); err != nil {
		return err
	}
	if existing.Tree.SHA != tree.Head || len(existing.Parents) != 1 || existing.Parents[0].SHA != parent ||
		!strings.HasSuffix(existing.Message, "\n\n"+marker) {
		return fmt.Errorf("existing migration branch differs from approved patch")
	}
	return nil
}
