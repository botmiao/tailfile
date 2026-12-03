package gui

import (
	"testing"

	"tailfile.local/internal/agent"
)

func TestPermOctalAndSymbolicRoundTrip(t *testing.T) {
	cases := []struct {
		raw      string
		wantMode uint32
		wantOct  string
		wantSym  string
	}{
		{"644", 0o644, "644", "rw-r--r--"},
		{"0755", 0o755, "755", "rwxr-xr-x"},
		{"0o600", 0o600, "600", "rw-------"},
		{"4755", 0o4755, "4755", "rwsr-xr-x"},
		{"2750", 0o2750, "2750", "rwxr-s---"},
		{"1777", 0o1777, "1777", "rwxrwxrwt"},
		{"4644", 0o4644, "4644", "rwSr--r--"},
		{"1776", 0o1776, "1776", "rwxrwxrwT"},
	}
	for _, tc := range cases {
		m, err := ParseOctalMode(tc.raw)
		if err != nil {
			t.Fatalf("ParseOctalMode(%q) error: %v", tc.raw, err)
		}
		if m != tc.wantMode {
			t.Fatalf("ParseOctalMode(%q) = %04o, want %04o", tc.raw, m, tc.wantMode)
		}
		if got := FormatOctalMode(m); got != tc.wantOct {
			t.Fatalf("FormatOctalMode(%04o) = %q, want %q", m, got, tc.wantOct)
		}
		if got := FormatSymbolicMode(m); got != tc.wantSym {
			t.Fatalf("FormatSymbolicMode(%04o) = %q, want %q", m, got, tc.wantSym)
		}
		if parsed, ok := ParseModeString(tc.wantSym); !ok || parsed != tc.wantMode {
			t.Fatalf("ParseModeString(%q) = (%04o, %v), want (%04o, true)", tc.wantSym, parsed, ok, tc.wantMode)
		}
	}

	for _, bad := range []string{"", "64", "00644", "789", "abc", "-1", "8000"} {
		if _, err := ParseOctalMode(bad); err == nil {
			t.Fatalf("ParseOctalMode(%q) should fail", bad)
		}
	}

	// Go FileMode.String() forms including special bits.
	for _, tc := range []struct {
		str  string
		want uint32
	}{
		{"-rw-r--r--", 0o644},
		{"drwxr-xr-x", 0o755},
		{"urwxr-xr-x", 0o4755},
		{"ugtrwxr-xr-x", 0o7755},
	} {
		got, ok := ParseModeString(tc.str)
		if !ok || got != tc.want {
			t.Fatalf("ParseModeString(%q) = (%04o, %v), want (%04o, true)", tc.str, got, ok, tc.want)
		}
	}
}

func TestApplySymbolicMode(t *testing.T) {
	cases := []struct {
		base  uint32
		expr  string
		isDir bool
		want  uint32
	}{
		{0o644, "rwxr-xr-x", false, 0o755},
		{0o644, "-rw-------", false, 0o600},
		{0o644, "drwxr-x---", true, 0o750},
		{0o644, "u+x", false, 0o744},
		{0o666, "go-w", false, 0o644},
		{0o755, "a=r", false, 0o444},
		{0o000, "u=rwx,g=rx,o=", false, 0o750},
		{0o644, "+X", false, 0o644},
		{0o644, "+X", true, 0o755},
		{0o644, "a+X", false, 0o644},
		{0o744, "a+X", false, 0o755},
		{0o755, "u+s", false, 0o4755},
		{0o755, "+t", true, 0o1755},
		{0o4755, "u-s", false, 0o0755},
	}
	for _, tc := range cases {
		got, err := ApplySymbolicMode(tc.base, tc.expr, tc.isDir)
		if err != nil {
			t.Fatalf("ApplySymbolicMode(%04o, %q, %v) error: %v", tc.base, tc.expr, tc.isDir, err)
		}
		if got != tc.want {
			t.Fatalf("ApplySymbolicMode(%04o, %q, %v) = %04o, want %04o", tc.base, tc.expr, tc.isDir, got, tc.want)
		}
	}

	for _, bad := range []string{"", "u+x,", "z+x", "u", "u+q", "rw-r-"} {
		if _, err := ApplySymbolicMode(0o644, bad, false); err == nil {
			t.Fatalf("ApplySymbolicMode(%q) should fail", bad)
		}
	}
}

func TestPermEditorStateSyncAndWindows(t *testing.T) {
	pe := NewPermEditorState("alpha", agent.Entry{
		Name: "script.sh",
		Path: "/srv/alpha/script.sh",
		Perm: 0o644,
	}, PermPlatformPOSIX)
	if pe.Dirty() || pe.CanSubmit() {
		t.Fatal("fresh PermEditorState should not be dirty or submittable")
	}

	// Checkbox bit toggle updates octal + symbolic.
	pe.SetBit(0o100, true)
	if pe.Mode != 0o744 || pe.OctalInput != "744" || pe.SymbolicInput != "rwxr--r--" || !pe.CanSubmit() {
		t.Fatalf("unexpected state after SetBit(0100, true): %+v", pe)
	}

	// Partial invalid octal text preserves OctalInput verbatim and blocks submit without clobbering Mode.
	pe.ApplyOctalText("75")
	if pe.OctalInput != "75" || pe.OctalErr == "" || pe.CanSubmit() || pe.Mode != 0o744 {
		t.Fatalf("partial octal input handling wrong: %+v", pe)
	}
	pe.ApplyOctalText("750")
	if pe.OctalErr != "" || pe.Mode != 0o750 || pe.SymbolicInput != "rwxr-x---" || !pe.CanSubmit() {
		t.Fatalf("valid octal sync failed: %+v", pe)
	}

	// Partial symbolic text preserves SymbolicInput verbatim, then valid clause updates Mode + OctalInput.
	pe.ApplySymbolicText("u+")
	if pe.SymbolicInput != "u+" {
		t.Fatalf("partial symbolic text rewritten: %q", pe.SymbolicInput)
	}
	pe.ApplySymbolicText("u+x,go-r")
	if pe.SymbolicErr != "" || pe.Mode != 0o700 || pe.OctalInput != "700" {
		t.Fatalf("symbolic clause sync failed: %+v", pe)
	}

	// Windows read-only state transitions.
	win := NewPermEditorState("beta", agent.Entry{
		Name:     "inbox.txt",
		Path:     `C:\beta\inbox.txt`,
		ReadOnly: false,
	}, PermPlatformWindows)
	if win.Dirty() || win.CanSubmit() {
		t.Fatal("fresh Windows PermEditorState should not be dirty")
	}
	win.ReadOnly = true
	if !win.Dirty() || !win.CanSubmit() {
		t.Fatal("toggling Windows ReadOnly should mark dirty & submittable")
	}
}
