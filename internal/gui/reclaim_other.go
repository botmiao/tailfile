//go:build !windows

package gui

import (
	"runtime"
	"runtime/debug"
)

func reclaimBackgroundMemory() {
	runtime.GC()
	debug.FreeOSMemory()
}
