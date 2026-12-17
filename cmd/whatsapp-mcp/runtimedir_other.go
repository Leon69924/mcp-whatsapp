//go:build !unix

package main

import "errors"

// checkRuntimeDir: without POSIX owners and modes a directory cannot be shown
// to be private.
func checkRuntimeDir(string) error {
	return errors.New("opening the browser is not supported on this system")
}
