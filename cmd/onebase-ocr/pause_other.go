//go:build !windows

package main

func launchedWithOwnConsole() bool {
	return false
}
