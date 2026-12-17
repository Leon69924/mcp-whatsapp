//go:build unix

package main

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// checkRuntimeDir requires a directory that only this user can enter.
func checkRuntimeDir(dir string) error {
	if dir == "" {
		return errors.New("XDG_RUNTIME_DIR is not set: there is no private place for the sign-in file")
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("XDG_RUNTIME_DIR: %w", err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm() != 0o700 || int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("XDG_RUNTIME_DIR %s must be a directory of your user with mode 0700", dir)
	}
	return nil
}
