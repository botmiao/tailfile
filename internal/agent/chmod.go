package agent

import (
	"io/fs"
	"os"
)

func fileModeToPOSIX(m fs.FileMode) uint32 {
	perm := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		perm |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		perm |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		perm |= 0o1000
	}
	return perm
}

func posixToFileMode(perm uint32) fs.FileMode {
	m := fs.FileMode(perm & 0o777)
	if perm&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if perm&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if perm&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	return m
}

// Chmod updates POSIX permissions or Windows read-only attributes on a path within WriteRoots.
func (s *Server) Chmod(req ChmodRequest) (Entry, error) {
	return s.chmod(s.roots, req)
}

func (s *Server) chmod(roots Roots, req ChmodRequest) (Entry, error) {
	if req.Mode == nil && req.ReadOnly == nil {
		return Entry{}, statusErr(400, "mode or readOnly is required")
	}
	if req.Mode != nil && *req.Mode > 0o7777 {
		return Entry{}, statusErr(400, "mode must be between 0000 and 7777")
	}
	clean, err := roots.Resolve(req.Path, true)
	if err != nil {
		return Entry{}, err
	}
	resolved, err := resolveExisting(clean)
	if err != nil {
		return Entry{}, err
	}
	if !roots.canWrite(resolved) {
		if roots.canRead(resolved) {
			return Entry{}, errReadOnly
		}
		return Entry{}, errForbidden
	}
	if isConfiguredRoot(roots, resolved) || isConfiguredRoot(roots, clean) {
		return Entry{}, statusErr(403, "refusing to change permissions of a configured root")
	}
	st, err := os.Lstat(clean)
	if err != nil {
		return Entry{}, err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return Entry{}, statusErr(400, "cannot change permissions of a symlink")
	}
	if err := applyChmod(resolved, st, req.Mode, req.ReadOnly); err != nil {
		return Entry{}, err
	}
	return s.stat(roots, clean)
}
