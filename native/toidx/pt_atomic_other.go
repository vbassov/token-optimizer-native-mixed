//go:build !windows

package main

import "os"

// openFileShared is os.Open (POSIX never blocks a rename over an open file).
func openFileShared(path string) (*os.File, error) { return os.Open(path) }

// ptRenameReplace is os.Rename.
func ptRenameReplace(src, dst string) error { return os.Rename(src, dst) }

// readFileShared is os.ReadFile.
func readFileShared(path string) ([]byte, error) { return os.ReadFile(path) }
