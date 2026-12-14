//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package migration

import (
	"fmt"
	"io"
	"os"
	"syscall"
)

func lockDirectory(path string) (*os.File, error) {
	return flock(os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600))
}

func lockStateRoot(root *os.Root) (*os.File, error) {
	return flock(root.OpenFile(".lock", os.O_CREATE|os.O_RDWR, 0600))
}

func flock(file *os.File, err error) (*os.File, error) {
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func prepareStateDirectory(path string) error { return os.MkdirAll(path, 0700) }

func prepareOpenedState(root *os.Root) error {
	info, err := root.Lstat(".")
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0022 != 0 {
		return fmt.Errorf("state directory must be owned by the service account and protected against writes by others: %s", root.Name())
	}
	if info.Mode().Perm()&0077 == 0 {
		return nil
	}
	// A caller can supply a newly created, empty directory with the standard
	// umask. Restrict it before creating the lockfile or writing any snapshots.
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	entries, err := dir.Readdirnames(1)
	if err != nil && err != io.EOF {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("existing state directory must be private: %s", root.Name())
	}
	if err := dir.Chmod(0700); err != nil {
		return err
	}
	return verifyOpenedState(root, ".", true)
}

func verifyOpenedState(root *os.Root, name string, directory bool) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if (directory && !info.IsDir()) || (!directory && !info.Mode().IsRegular()) ||
		info.Mode().Perm()&0077 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("state path must be private, regular and owned by the service account: %s/%s", root.Name(), name)
	}
	return nil
}
