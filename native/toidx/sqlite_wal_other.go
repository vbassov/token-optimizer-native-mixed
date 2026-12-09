//go:build !windows

package main

// sqlVolumeRemote: the network-drive check is Windows only.
func sqlVolumeRemote(vol string) bool { return false }
