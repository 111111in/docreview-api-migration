package migration

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"docreview/internal/source"
)

func git(ctx context.Context, repo, input string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-replace-objects", "-C", repo}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1")
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if exit, ok := err.(*exec.ExitError); ok {
		message := strings.TrimSpace(string(exit.Stderr))
		if message != "" {
			return nil, fmt.Errorf("git %s: %s", args[0], message)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", args[0], err)
	}
	return out, nil
}

func providerSnapshots(ctx context.Context, m *Migration) (base, head *source.Git, err error) {
	repo := m.Provider.Repo
	if m.Provider.Fetch {
		_, baseErr := source.OpenGit(ctx, repo, m.Pull.Base)
		_, headErr := source.OpenGit(ctx, repo, m.Pull.Head)
		if baseErr != nil || headErr != nil {
			remote := "https://github.com/" + m.Provider.GitHub + ".git"
			ref := fmt.Sprintf("refs/pull/%d/head", m.Pull.Number)
			if _, err := git(ctx, repo, "", "fetch", "--no-tags", "--no-write-fetch-head", "--no-auto-maintenance", "--", remote, m.Pull.Base, ref); err != nil {
				return nil, nil, err
			}
		}
	}
	base, err = source.OpenGit(ctx, repo, m.Pull.Base)
	if err != nil {
		return nil, nil, err
	}
	head, err = source.OpenGit(ctx, repo, m.Pull.Head)
	if err != nil {
		return nil, nil, err
	}
	return base, head, nil
}

func consumerRevision(ctx context.Context, target *Consumer) (string, error) {
	ref := target.Ref
	if target.Fetch {
		branch := "refs/heads/" + target.Branch
		if _, err := git(ctx, target.Repo, "", "check-ref-format", branch); err != nil {
			return "", err
		}
		// Each process reads the ref it fetched, even when mirrors are shared.
		ref = "refs/docreview/fetch/" + rand.Text()
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			git(cleanup, target.Repo, "", "update-ref", "-d", ref)
		}()
		remote := "https://github.com/" + target.GitHub + ".git"
		if _, err := git(ctx, target.Repo, "", "fetch", "--no-tags", "--no-write-fetch-head", "--no-auto-maintenance", "--",
			remote, "+"+branch+":"+ref); err != nil {
			return "", err
		}
	}
	snapshot, err := source.OpenGit(ctx, target.Repo, ref)
	if err != nil {
		return "", err
	}
	revision := snapshot.Revision()
	if !shaPattern.MatchString(revision) {
		return "", fmt.Errorf("unsupported Git revision %q", revision)
	}
	return revision, nil
}

type treeFile struct {
	Path    string `json:"path"`
	Mode    string `json:"mode"`
	Type    string `json:"type"`
	Content string `json:"content"`
}

type patchedTree struct {
	Base  string
	Head  string
	Files []treeFile
}

// Build the exact patched tree using a disposable Git index and object database.
// The consumer's checkout and index are untouched, and no repository code runs.
func verifyPatch(ctx context.Context, repo, revision, patch string, readFiles bool) (patchedTree, error) {
	var tree patchedTree
	dir, err := os.MkdirTemp("", "docreview-tree-*")
	if err != nil {
		return tree, err
	}
	defer os.RemoveAll(dir)
	if _, err := git(ctx, dir, "", "init", "--bare", "--quiet", "--object-format=sha1"); err != nil {
		return tree, err
	}
	objects, err := git(ctx, repo, "", "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return tree, err
	}
	if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), objects, 0600); err != nil {
		return tree, err
	}
	if _, err := git(ctx, dir, "", "read-tree", revision); err != nil {
		return tree, err
	}
	if _, err := git(ctx, dir, patch, "apply", "--cached", "--whitespace=nowarn"); err != nil {
		return tree, err
	}
	base, err := git(ctx, dir, "", "rev-parse", revision+"^{tree}")
	if err != nil {
		return tree, err
	}
	head, err := git(ctx, dir, "", "write-tree")
	if err != nil {
		return tree, err
	}
	tree.Base, tree.Head = strings.TrimSpace(string(base)), strings.TrimSpace(string(head))
	if tree.Base == tree.Head {
		return tree, fmt.Errorf("patch did not modify the Git tree")
	}
	if !readFiles {
		return tree, nil
	}
	changes, err := git(ctx, dir, "", "diff-tree", "-r", "-z", "--no-abbrev", tree.Base, tree.Head)
	if err != nil {
		return tree, err
	}
	for change := range slices.Chunk(strings.Split(strings.TrimSuffix(string(changes), "\x00"), "\x00"), 2) {
		meta := strings.Fields(change[0])
		if len(change) != 2 || len(meta) != 5 || meta[0] != ":"+meta[1] || meta[4] != "M" ||
			(meta[1] != "100644" && meta[1] != "100755") {
			return tree, fmt.Errorf("patch must modify existing regular files")
		}
		blob, err := git(ctx, dir, "", "cat-file", "blob", meta[3])
		if err != nil {
			return tree, err
		}
		if len(blob) > source.MaxFileBytes || !utf8.Valid(blob) {
			return tree, fmt.Errorf("unsupported GitHub file contents at %q", change[1])
		}
		tree.Files = append(tree.Files, treeFile{Path: change[1], Mode: meta[1], Type: "blob", Content: string(blob)})
	}
	return tree, nil
}
