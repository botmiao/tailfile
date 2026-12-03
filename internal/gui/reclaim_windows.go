//go:build windows

package gui

import (
	"runtime"
	"runtime/debug"
	"syscall"
)

var (
	reclaimKernel32            = syscall.NewLazyDLL("kernel32.dll")
	procGetCurrentProcess      = reclaimKernel32.NewProc("GetCurrentProcess")
	procSetProcessWorkingSetSz = reclaimKernel32.NewProc("SetProcessWorkingSetSize")
)

func reclaimBackgroundMemory() {
	runtime.GC()
	debug.FreeOSMemory()
	h, _, _ := procGetCurrentProcess.Call()
	if h != 0 {
		neg1 := ^uintptr(0)
		_, _, _ = procSetProcessWorkingSetSz.Call(h, neg1, neg1)
	}
}
