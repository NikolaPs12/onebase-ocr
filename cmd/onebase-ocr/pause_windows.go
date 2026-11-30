//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

var (
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procGetConsoleProcList = kernel32.NewProc("GetConsoleProcessList")
)

// launchedWithOwnConsole возвращает true, если процесс запущен в собственном
// консольном окне (типичный запуск двойным кликом в Проводнике Windows).
func launchedWithOwnConsole() bool {
	var pids [2]uint32
	r1, _, _ := procGetConsoleProcList.Call(
		uintptr(unsafe.Pointer(&pids[0])), //nolint:gosec // G103: передача буфера в WinAPI GetConsoleProcessList
		uintptr(len(pids)),
	)
	return r1 == 1
}
