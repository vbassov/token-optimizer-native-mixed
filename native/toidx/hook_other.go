//go:build !windows

package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
)

// The hook front door is Windows-only: on POSIX, the Stop hook needs the
// parent's start time (process_identity), which is not ported.
func hookPlatformSupported() bool { return false }

func privateFile(string, fs.FileInfo) bool { return false }

func hookStdin() *os.File { return nil }

func stdinEOF(err error) bool { return errors.Is(err, io.EOF) }
