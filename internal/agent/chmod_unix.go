//go:build !windows

package agent

import (
	"io/fs"
	"os"
)

func entryPermInfo(_ string, info os.FileInfo) (uint32, bool) {
	perm := fileModeToPOSIX(info.Mode())
	return perm, info.Mode().Perm()&0o222 == 0
}

func applyChmod(resolved string, st os.FileInfo, mode *uint32, readOnly *bool) error {
	var target fs.FileMode
	if mode != nil {
		target = posixToFileMode(*mode)
	} else {
		cur := fileModeToPOSIX(st.Mode())
		if *readOnly {
			cur &^= 0o222
		} else {
			cur |= 0o200
		}
		target = posixToFileMode(cur)
	}
	return os.Chmod(resolved, target)
}
