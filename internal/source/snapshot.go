// Package source reads bounded, immutable inputs from a directory or a Git tree.
package source

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
	"sync/atomic"
)

const (
	MaxFileBytes   = 8 << 20
	maxScanBytes   = 64 << 20
	maxTreeBytes   = 8 << 20
	maxSourceFiles = 512
)

var errScanBudget = errors.New("repository scan budget exceeded")

type scanBudgetKey struct{}

type scanBudget struct {
	files atomic.Int64
	bytes atomic.Int64
}

// WithScanBudget shares the limits across snapshots belonging to one scan.
func WithScanBudget(ctx context.Context) context.Context {
	if ctx.Value(scanBudgetKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, scanBudgetKey{}, new(scanBudget))
}

func (b *scanBudget) open() error {
	if b.files.Add(1) > maxSourceFiles || b.bytes.Load() >= maxScanBytes {
		return errScanBudget
	}
	return nil
}

func (b *scanBudget) account(data []byte) error {
	if b.bytes.Add(int64(len(data))) > maxScanBytes {
		return errScanBudget
	}
	return nil
}

type Snapshot interface {
	Read(name string) ([]byte, error)
	Markdown(roots []string) ([]string, error)
}

func valid(name string) bool {
	return fs.ValidPath(name) && name != "." && !strings.ContainsAny(name, "\\:\r\n\t")
}

func markdown(name string) bool {
	return valid(name) && strings.EqualFold(path.Ext(name), ".md")
}

func checkRoots(roots []string) error {
	for _, name := range roots {
		if name != "." && !valid(name) {
			return fmt.Errorf("invalid search path %q", name)
		}
	}
	return nil
}

func readLimited(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, MaxFileBytes+1))
	if len(data) > MaxFileBytes {
		return data, fmt.Errorf("file exceeds %d bytes", MaxFileBytes)
	}
	return data, err
}

type Directory struct {
	root   *os.Root
	budget scanBudget
}

func OpenDirectory(name string) (*Directory, error) {
	root, err := os.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	return &Directory{root: root}, nil
}

func (d *Directory) Close() error { return d.root.Close() }

func (d *Directory) Read(name string) ([]byte, error) {
	if !valid(name) {
		return nil, fmt.Errorf("invalid path %q", name)
	}
	if err := d.budget.open(); err != nil {
		return nil, err
	}
	info, err := d.root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", name)
	}
	file, err := d.root.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := readLimited(file)
	if err := errors.Join(err, d.budget.account(data)); err != nil {
		return nil, err
	}
	return data, nil
}

func (d *Directory) Markdown(roots []string) ([]string, error) {
	return d.files(roots, markdown)
}

func (d *Directory) Go(roots []string) ([]string, error) {
	return d.files(roots, goSource)
}

func (d *Directory) files(roots []string, match func(string) bool) ([]string, error) {
	if err := checkRoots(roots); err != nil {
		return nil, err
	}
	var result []string
	seen := make(map[string]bool)
	for _, name := range roots {
		err := fs.WalkDir(d.root.FS(), name, func(file string, entry fs.DirEntry, err error) error {
			if err != nil {
				if file == name && errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				return err
			}
			if entry.IsDir() && file != name && path.Base(file) == ".git" {
				return fs.SkipDir
			}
			if entry.Type().IsRegular() && match(file) && !seen[file] {
				if len(result) == maxSourceFiles {
					return errScanBudget
				}
				result = append(result, file)
				seen[file] = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	slices.Sort(result)
	return slices.Compact(result), nil
}

type Git struct {
	ctx  context.Context
	repo string
	rev  string
}

func OpenGit(ctx context.Context, repo, ref string) (*Git, error) {
	git := &Git{ctx: WithScanBudget(ctx), repo: repo}
	data, err := git.command("rev-parse", "--verify", "--end-of-options", ref+"^{commit}").Output()
	if err != nil {
		return nil, fmt.Errorf("resolve Git ref %q: %w", ref, explain(err))
	}
	git.rev = strings.TrimSpace(string(data))
	return git, nil
}

func (g *Git) Revision() string { return g.rev }

// MergeBase finds the fork point so unrelated changes on the base branch
// do not get attributed to the proposed PR.
func (g *Git) MergeBase(head *Git) (*Git, error) {
	data, err := g.command("merge-base", g.rev, head.rev).Output()
	if err != nil {
		return nil, fmt.Errorf("find Git merge base: %w", explain(err))
	}
	return OpenGit(g.ctx, g.repo, strings.TrimSpace(string(data)))
}

func (g *Git) command(args ...string) *exec.Cmd {
	cmd := exec.CommandContext(g.ctx, "git", append([]string{"--no-replace-objects", "--literal-pathspecs", "-C", g.repo}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1")
	return cmd
}

func explain(err error) error {
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		return errors.New(strings.TrimSpace(string(exit.Stderr)))
	}
	return err
}

func (g *Git) Read(name string) ([]byte, error) {
	if !valid(name) {
		return nil, fmt.Errorf("invalid path %q", name)
	}
	budget := g.ctx.Value(scanBudgetKey{}).(*scanBudget)
	if err := budget.open(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(g.ctx)
	defer cancel()
	reader := *g
	reader.ctx = ctx
	cmd := reader.command("cat-file", "blob", g.rev+":"+name)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	data, readErr := readLimited(stdout)
	readErr = errors.Join(readErr, budget.account(data))
	if readErr != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	if readErr != nil {
		return nil, fmt.Errorf("read %s: %w", name, readErr)
	}
	if waitErr != nil {
		return nil, fmt.Errorf("read %s at %s: %s", name, g.rev, strings.TrimSpace(stderr.String()))
	}
	return data, nil
}

func (g *Git) Markdown(roots []string) ([]string, error) {
	return g.files(roots, markdown)
}

func (g *Git) Go(roots []string) ([]string, error) {
	return g.files(roots, goSource)
}

func (g *Git) files(roots []string, match func(string) bool) ([]string, error) {
	if err := checkRoots(roots); err != nil {
		return nil, err
	}
	// Filter with literal pathspecs. A spec such as "*.md" is never expanded.
	args := []string{"ls-tree", "-rz", "--full-tree", g.rev, "--"}
	if !slices.Contains(roots, ".") {
		for _, name := range roots {
			args = append(args, name)
		}
	}
	ctx, cancel := context.WithCancel(g.ctx)
	defer cancel()
	reader := *g
	reader.ctx = ctx
	cmd := reader.command(args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(stdout, maxTreeBytes+1))
	if err != nil || len(data) > maxTreeBytes {
		cancel()
		cmd.Wait()
		if err == nil {
			err = errScanBudget
		}
		return nil, err
	}
	err = cmd.Wait()
	if err != nil {
		return nil, fmt.Errorf("list Git tree: %w", explain(err))
	}
	var result []string
	for entry := range strings.SplitSeq(string(data), "\x00") {
		meta, name, _ := strings.Cut(entry, "\t")
		if (strings.HasPrefix(meta, "100644 blob ") || strings.HasPrefix(meta, "100755 blob ")) && match(name) {
			if len(result) == maxSourceFiles {
				return nil, errScanBudget
			}
			result = append(result, name)
		}
	}
	slices.Sort(result)
	return result, nil
}

func goSource(name string) bool {
	if !valid(name) || !strings.HasSuffix(name, ".go") {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "vendor" || part == "testdata" || strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_") {
			return false
		}
	}
	return true
}
