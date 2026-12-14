package migration

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	maxMirrorBytes      = 2 << 30
	maxFetchGrowth      = 256 << 20
	mirrorFetchLockName = "docreview-fetch.lock"
)

var errMirrorBudget = errors.New("Git mirror disk budget exceeded")

func mirrorUsage(ctx context.Context, dir fs.FS, limit int64) (int64, error) {
	var total int64
	err := fs.WalkDir(dir, ".", func(path string, entry fs.DirEntry, err error) error {
		if path == mirrorFetchLockName {
			return nil
		}
		if path != "." && errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // Git atomically renames temporary objects during fetch.
		}
		if err != nil {
			return err
		}
		total += info.Size()
		if total >= limit {
			return errMirrorBudget
		}
		return nil
	})
	return total, err
}

func fetchMirror(ctx context.Context, repo string, args ...string) error {
	common, err := git(ctx, repo, "", "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	root, err := filepath.Abs(strings.TrimSpace(string(common)))
	if err != nil {
		return fmt.Errorf("resolve Git mirror directory: %w", err)
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return fmt.Errorf("open Git mirror directory: %w", err)
	}
	defer dir.Close()
	path, err := git(ctx, repo, "", "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return err
	}
	objects, err := filepath.Abs(strings.TrimSpace(string(path)))
	if err != nil {
		return fmt.Errorf("resolve Git object directory: %w", err)
	}
	relative, err := filepath.Rel(root, objects)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("Git fetch object directory is outside the quota-managed mirror")
	}
	if info, err := dir.Stat(relative); err != nil || !info.IsDir() {
		return errors.New("Git fetch object directory is not accessible inside the quota-managed mirror")
	}
	lock, err := lockDirectory(filepath.Join(root, mirrorFetchLockName))
	if err != nil {
		return errors.New("Git mirror is busy or its quota lock is unavailable")
	}
	defer lock.Close()
	before, err := mirrorUsage(ctx, dir.FS(), maxMirrorBytes)
	if err != nil {
		return fmt.Errorf("check Git mirror before fetching: %w", err)
	}
	limit := min(before+maxFetchGrowth, maxMirrorBytes)
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := git(child, repo, "", append([]string{"fetch", "--no-tags", "--no-write-fetch-head", "--no-auto-maintenance", "--"}, args...)...)
		done <- err
	}()
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			_, sizeErr := mirrorUsage(ctx, dir.FS(), limit)
			return errors.Join(err, sizeErr)
		case <-tick.C:
			if _, err := mirrorUsage(ctx, dir.FS(), limit); err != nil {
				cancel()
				<-done
				return err
			}
		case <-ctx.Done():
			cancel()
			<-done
			return ctx.Err()
		}
	}
}
