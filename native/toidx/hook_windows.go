//go:build windows

package main

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"
)

func hookPlatformSupported() bool { return true }

// privateFile: the file lives under the user's own profile; Windows ACLs keep
// it private there.
func privateFile(string, fs.FileInfo) bool { return true }

func stdStream(f *os.File) *os.File {
	if f == nil || syscall.Handle(f.Fd()) == syscall.InvalidHandle || f.Fd() == 0 {
		return nil // exec passes NUL, like run.py's subprocess.DEVNULL
	}
	return f
}

// hookStdin is this process's stdin when it is a usable handle, else nil.
func hookStdin() *os.File { return stdStream(os.Stdin) }

// stdinEOF: the writer closed its end (a closed pipe reads as
// ERROR_BROKEN_PIPE where Go does not already map it to io.EOF).
func stdinEOF(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, syscall.ERROR_BROKEN_PIPE)
}
