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
)

const MaxFileBytes = 8 << 20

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
		return nil, fmt.Errorf("file exceeds %d bytes", MaxFileBytes)
	}
	return data, err
}

type Directory struct{ root *os.Root }

func OpenDirectory(name string) (*Directory, error) {
	root, err := os.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	return &Directory{root}, nil
}

func (d *Directory) Close() error { return d.root.Close() }

func (d *Directory) Read(name string) ([]byte, error) {
	if !valid(name) {
		return nil, fmt.Errorf("invalid path %q", name)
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
	return readLimited(file)
}

func (d *Directory) Markdown(roots []string) ([]string, error) {
	return d.files(roots, markdown)
}

func (d *Directory) Go(roots []string) ([]string, error) {
	return d.files(roots, productionGo)
}

func (d *Directory) files(roots []string, match func(string) bool) ([]string, error) {
	if err := checkRoots(roots); err != nil {
		return nil, err
	}
	var result []string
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
			if entry.Type().IsRegular() && match(file) {
				result = append(result, file)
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
	git := &Git{ctx: ctx, repo: repo}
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
	return g.files(roots, productionGo)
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
	data, err := g.command(args...).Output()
	if err != nil {
		return nil, fmt.Errorf("list Git tree: %w", explain(err))
	}
	var result []string
	for entry := range strings.SplitSeq(string(data), "\x00") {
		meta, name, _ := strings.Cut(entry, "\t")
		if (strings.HasPrefix(meta, "100644 blob ") || strings.HasPrefix(meta, "100755 blob ")) && match(name) {
			result = append(result, name)
		}
	}
	slices.Sort(result)
	return result, nil
}

func productionGo(name string) bool {
	if !valid(name) || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == "vendor" || part == "testdata" || strings.HasPrefix(part, ".") || strings.HasPrefix(part, "_") {
			return false
		}
	}
	return true
}
