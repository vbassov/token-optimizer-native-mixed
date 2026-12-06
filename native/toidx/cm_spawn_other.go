//go:build !windows

package main

import "os/exec"

func cmSpawnDetached(argv []string) bool {
	cmd := exec.Command(argv[0], argv[1:]...)
	if cmd.Start() != nil {
		return false
	}
	_ = cmd.Process.Release()
	return true
}
