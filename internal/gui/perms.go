package gui

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"tailfile.local/internal/agent"
)

// PermPlatform selects whether permission editing exposes full POSIX bits or Windows read-only.
type PermPlatform uint8

const (
	PermPlatformPOSIX PermPlatform = iota
	PermPlatformWindows
)

// PermPlatformForOS maps a node OS string into POSIX or Windows permission semantics.
func PermPlatformForOS(osStr string) PermPlatform {
	if ClassifyOS(osStr) == OsWindows {
		return PermPlatformWindows
	}
	return PermPlatformPOSIX
}

// PermPreset defines a quick permission preset button in the POSIX permission editor.
type PermPreset struct {
	Label string
	Octal string
	Mode  uint32
}

var filePermPresets = []PermPreset{
	{Label: "644 默认文件", Octal: "644", Mode: 0o644},
	{Label: "600 仅所有者", Octal: "600", Mode: 0o600},
	{Label: "755 可执行", Octal: "755", Mode: 0o755},
	{Label: "444 只读", Octal: "444", Mode: 0o444},
}

var dirPermPresets = []PermPreset{
	{Label: "755 默认目录", Octal: "755", Mode: 0o755},
	{Label: "700 仅所有者", Octal: "700", Mode: 0o700},
	{Label: "775 组可写", Octal: "775", Mode: 0o775},
	{Label: "555 只读", Octal: "555", Mode: 0o555},
}

// PresetsFor returns common permission presets for a directory or regular file.
func PresetsFor(isDir bool) []PermPreset {
	if isDir {
		return dirPermPresets
	}
	return filePermPresets
}

// ParseOctalMode parses a 3- or 4-digit octal permission string (optional 0o prefix).
func ParseOctalMode(raw string) (uint32, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "0o") || strings.HasPrefix(s, "0O") {
		s = s[2:]
	}
	if len(s) != 3 && len(s) != 4 {
		return 0, errors.New("请输入 3 或 4 位八进制权限（如 644 或 0755）")
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '7' {
			return 0, errors.New("八进制权限仅允许 0 到 7")
		}
	}
	v, err := strconv.ParseUint(s, 8, 32)
	if err != nil || v > 0o7777 {
		return 0, errors.New("权限值必须在 0000 到 7777 之间")
	}
	return uint32(v), nil
}

// FormatOctalMode formats a POSIX mode as 3 octal digits, or 4 digits when special bits are set.
func FormatOctalMode(mode uint32) string {
	m := mode & 0o7777
	if m&0o7000 != 0 {
		return fmt.Sprintf("%04o", m)
	}
	return fmt.Sprintf("%03o", m)
}

// FormatSymbolicMode formats a POSIX mode into a 9-character string (e.g. rwxr-xr-x).
func FormatSymbolicMode(mode uint32) string {
	m := mode & 0o7777
	var buf [9]byte
	triads := [3]struct {
		shift   uint
		special uint32
		ch      [2]byte
	}{
		{6, 0o4000, [2]byte{'S', 's'}},
		{3, 0o2000, [2]byte{'S', 's'}},
		{0, 0o1000, [2]byte{'T', 't'}},
	}
	for i, tr := range triads {
		bits := (m >> tr.shift) & 0o7
		off := i * 3
		buf[off] = '-'
		buf[off+1] = '-'
		buf[off+2] = '-'
		if bits&4 != 0 {
			buf[off] = 'r'
		}
		if bits&2 != 0 {
			buf[off+1] = 'w'
		}
		execOn := bits&1 != 0
		if m&tr.special != 0 {
			if execOn {
				buf[off+2] = tr.ch[1]
			} else {
				buf[off+2] = tr.ch[0]
			}
		} else if execOn {
			buf[off+2] = 'x'
		}
	}
	return string(buf[:])
}

// ParseModeString extracts POSIX mode bits from a 9-char symbolic or Go/ls 10+-char mode string.
func ParseModeString(modeStr string) (uint32, bool) {
	s := strings.TrimSpace(modeStr)
	if len(s) < 9 {
		return 0, false
	}
	prefix := s[:len(s)-9]
	perm9 := s[len(s)-9:]

	var mode uint32
	for i := 0; i < len(prefix); i++ {
		switch prefix[i] {
		case '-', 'd', 'l', 'D', 'L', 'p', 'b', 'c', 'S', 's':
			if i == 0 {
				continue
			}
			// Go FileMode.String() never emits '-' or 'l' after index 0.
			if prefix[i] == '-' || prefix[i] == 'l' {
				return 0, false
			}
		case 'u':
			mode |= 0o4000
		case 'g':
			mode |= 0o2000
		case 't':
			mode |= 0o1000
		default:
			return 0, false
		}
	}

	shifts := [3]struct {
		shift   uint
		special uint32
		sLower  byte
		sUpper  byte
	}{
		{6, 0o4000, 's', 'S'},
		{3, 0o2000, 's', 'S'},
		{0, 0o1000, 't', 'T'},
	}
	for i, cfg := range shifts {
		off := i * 3
		r, w, x := perm9[off], perm9[off+1], perm9[off+2]
		switch r {
		case 'r':
			mode |= 4 << cfg.shift
		case '-':
		default:
			return 0, false
		}
		switch w {
		case 'w':
			mode |= 2 << cfg.shift
		case '-':
		default:
			return 0, false
		}
		switch x {
		case 'x':
			mode |= 1 << cfg.shift
		case cfg.sLower:
			mode |= (1 << cfg.shift) | cfg.special
		case cfg.sUpper:
			mode |= cfg.special
		case '-':
		default:
			return 0, false
		}
	}
	return mode, true
}

// ApplySymbolicMode applies a 9/10-char literal or comma-separated chmod clause (e.g. u+x,go-w) to base.
func ApplySymbolicMode(base uint32, expr string, isDir bool) (uint32, error) {
	s := strings.TrimSpace(expr)
	if s == "" {
		return 0, errors.New("请输入符号权限（如 rwxr-xr-x 或 u+x,go-w）")
	}
	if (len(s) == 9 || len(s) == 10) && !strings.ContainsAny(s, "+=,") {
		if parsed, ok := ParseModeString(s); ok {
			return parsed, nil
		}
	}

	cur := base & 0o7777
	clauses := strings.Split(s, ",")
	for _, rawClause := range clauses {
		clause := strings.TrimSpace(rawClause)
		if clause == "" {
			return 0, errors.New("权限表达式不能包含空子句")
		}
		var whoU, whoG, whoO, whoA bool
		i := 0
		for i < len(clause) {
			switch clause[i] {
			case 'u':
				whoU = true
			case 'g':
				whoG = true
			case 'o':
				whoO = true
			case 'a':
				whoA = true
			default:
				goto ops
			}
			i++
		}
	ops:
		if !whoU && !whoG && !whoO && !whoA {
			whoA = true
		}
		if whoA {
			whoU, whoG, whoO = true, true, true
		}
		if i >= len(clause) {
			return 0, errors.New("缺少操作符（+、- 或 =）")
		}
		var whoMask uint32
		if whoU {
			whoMask |= 0o700
		}
		if whoG {
			whoMask |= 0o070
		}
		if whoO {
			whoMask |= 0o007
		}

		for i < len(clause) {
			op := clause[i]
			if op != '+' && op != '-' && op != '=' {
				return 0, fmt.Errorf("无效的权限操作符 %q", string(op))
			}
			i++
			var addBits uint32
			for i < len(clause) {
				ch := clause[i]
				if ch == '+' || ch == '-' || ch == '=' {
					break
				}
				switch ch {
				case 'r':
					addBits |= 0o444 & whoMask
				case 'w':
					addBits |= 0o222 & whoMask
				case 'x':
					addBits |= 0o111 & whoMask
				case 'X':
					if isDir || cur&0o111 != 0 {
						addBits |= 0o111 & whoMask
					}
				case 's':
					if whoU {
						addBits |= 0o4000
					}
					if whoG {
						addBits |= 0o2000
					}
				case 't':
					if whoO || whoA {
						addBits |= 0o1000
					}
				default:
					return 0, fmt.Errorf("未知权限字符 %q", string(ch))
				}
				i++
			}
			switch op {
			case '+':
				cur |= addBits
			case '-':
				cur &^= addBits
			case '=':
				clearMask := whoMask
				if whoU {
					clearMask |= 0o4000
				}
				if whoG {
					clearMask |= 0o2000
				}
				if whoO || whoA {
					clearMask |= 0o1000
				}
				cur = (cur &^ clearMask) | addBits
			}
		}
	}
	return cur, nil
}

// EntryPOSIXMode returns the best available POSIX mode bits for e.
func EntryPOSIXMode(e agent.Entry) uint32 {
	if e.Perm != 0 {
		return e.Perm & 0o7777
	}
	if parsed, ok := ParseModeString(e.Mode); ok {
		return parsed
	}
	if e.IsDir {
		return 0o755
	}
	return 0o644
}

// EntryIsReadOnly reports whether e is marked read-only on Windows or lacks POSIX write bits.
func EntryIsReadOnly(e agent.Entry) bool {
	if e.ReadOnly {
		return true
	}
	if e.Perm != 0 {
		return e.Perm&0o222 == 0
	}
	if parsed, ok := ParseModeString(e.Mode); ok {
		return parsed&0o222 == 0
	}
	return false
}

// FormatEntryPermSummary formats entry permissions cleanly for the details pane.
func FormatEntryPermSummary(e agent.Entry, plat PermPlatform) string {
	if plat == PermPlatformWindows {
		if EntryIsReadOnly(e) {
			return "只读"
		}
		return "可读写"
	}
	mode := EntryPOSIXMode(e)
	return fmt.Sprintf("%s (%s)", FormatSymbolicMode(mode), FormatOctalMode(mode))
}

// PermEditorState owns draft edits in ModalPermissions without mutating Session entries until Save.
type PermEditorState struct {
	Node          string
	Path          string
	Name          string
	IsDir         bool
	Platform      PermPlatform
	OrigMode      uint32
	Mode          uint32
	OrigReadOnly  bool
	ReadOnly      bool
	OctalInput    string
	SymbolicInput string
	OctalErr      string
	SymbolicErr   string
	Saving        bool
	Err           string
}

// NewPermEditorState initializes a permission editor snapshot for an entry.
func NewPermEditorState(node string, e agent.Entry, plat PermPlatform) PermEditorState {
	mode := EntryPOSIXMode(e)
	ro := EntryIsReadOnly(e)
	return PermEditorState{
		Node:          node,
		Path:          e.Path,
		Name:          e.Name,
		IsDir:         e.IsDir,
		Platform:      plat,
		OrigMode:      mode,
		Mode:          mode,
		OrigReadOnly:  ro,
		ReadOnly:      ro,
		OctalInput:    FormatOctalMode(mode),
		SymbolicInput: FormatSymbolicMode(mode),
	}
}

// SetBit toggles a single POSIX permission bit and syncs octal/symbolic inputs.
func (p *PermEditorState) SetBit(bit uint32, on bool) {
	if on {
		p.Mode = (p.Mode | bit) & 0o7777
	} else {
		p.Mode = (p.Mode &^ bit) & 0o7777
	}
	p.ReadOnly = p.Mode&0o222 == 0
	p.OctalInput = FormatOctalMode(p.Mode)
	p.SymbolicInput = FormatSymbolicMode(p.Mode)
	p.OctalErr = ""
	p.SymbolicErr = ""
	p.Err = ""
}

// SetMode replaces Mode directly (e.g. from a quick preset) and syncs text inputs.
func (p *PermEditorState) SetMode(mode uint32) {
	p.Mode = mode & 0o7777
	p.ReadOnly = p.Mode&0o222 == 0
	p.OctalInput = FormatOctalMode(p.Mode)
	p.SymbolicInput = FormatSymbolicMode(p.Mode)
	p.OctalErr = ""
	p.SymbolicErr = ""
	p.Err = ""
}

// ApplyOctalText parses raw octal text without reformatting OctalInput so typing stays natural.
func (p *PermEditorState) ApplyOctalText(raw string) {
	p.OctalInput = raw
	p.Err = ""
	m, err := ParseOctalMode(raw)
	if err != nil {
		p.OctalErr = err.Error()
		return
	}
	p.OctalErr = ""
	p.SymbolicErr = ""
	p.Mode = m
	p.ReadOnly = m&0o222 == 0
	p.SymbolicInput = FormatSymbolicMode(m)
}

// ApplySymbolicText applies raw symbolic syntax against OrigMode without rewriting SymbolicInput.
func (p *PermEditorState) ApplySymbolicText(raw string) {
	p.SymbolicInput = raw
	p.Err = ""
	m, err := ApplySymbolicMode(p.OrigMode, raw, p.IsDir)
	if err != nil {
		p.SymbolicErr = err.Error()
		return
	}
	p.SymbolicErr = ""
	p.OctalErr = ""
	p.Mode = m
	p.ReadOnly = m&0o222 == 0
	p.OctalInput = FormatOctalMode(m)
}

// Dirty reports whether the pending permission differs from the entry's initial permission.
func (p PermEditorState) Dirty() bool {
	if p.Platform == PermPlatformWindows {
		return p.ReadOnly != p.OrigReadOnly
	}
	return p.Mode != p.OrigMode
}

// CanSubmit reports whether the permission dialog has a valid, changed target to apply.
func (p PermEditorState) CanSubmit() bool {
	if p.Saving {
		return false
	}
	if p.Platform == PermPlatformPOSIX && (p.OctalErr != "" || p.SymbolicErr != "") {
		return false
	}
	return p.Dirty()
}
