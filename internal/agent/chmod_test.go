package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestChmodSecurityAndValidation(t *testing.T) {
	_, ts, dir := newLocal(t, true)
	defer ts.Close()
	c := localClient(ts)
	ctx := context.Background()

	target := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(target, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ro := false
		_, _ = c.Chmod(ctx, ChmodRequest{Path: target, ReadOnly: &ro})
	})

	// Unauthenticated request rejected with 401.
	body := strings.NewReader(`{"path":"` + filepath.ToSlash(target) + `","readOnly":true}`)
	resp, err := httpPostNoAuth(ts.URL+"/v1/fs/chmod", body)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("chmod unauth status = %d, want 401", resp.StatusCode)
	}

	// Missing both mode and readOnly -> 400.
	if _, err := c.Chmod(ctx, ChmodRequest{Path: target}); err == nil {
		t.Fatal("expected error when both mode and readOnly are omitted")
	}

	// Out-of-range mode -> 400.
	badMode := uint32(0o10000)
	if _, err := c.Chmod(ctx, ChmodRequest{Path: target, Mode: &badMode}); err == nil {
		t.Fatal("expected error for mode > 07777")
	}

	// Configured root itself -> forbidden.
	roTrue := true
	if _, err := c.Chmod(ctx, ChmodRequest{Path: dir, ReadOnly: &roTrue}); err == nil {
		t.Fatal("expected chmod on configured root to fail")
	}

	// Traversal outside root -> forbidden.
	outside := filepath.Join(filepath.Dir(dir), "chmod-outside.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(outside) })
	evil := filepath.Join(dir, "..", filepath.Base(outside))
	if _, err := c.Chmod(ctx, ChmodRequest{Path: evil, ReadOnly: &roTrue}); err == nil {
		t.Fatal("expected chmod traversal outside root to fail")
	}

	// Read-only root -> forbidden.
	_, roTS, roDir := newLocal(t, false)
	defer roTS.Close()
	roClient := localClient(roTS)
	roFile := filepath.Join(roDir, "ro.txt")
	if err := os.WriteFile(roFile, []byte("ro"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := roClient.Chmod(ctx, ChmodRequest{Path: roFile, ReadOnly: &roTrue}); err == nil || !strings.Contains(strings.ToLower(err.Error()), "write") {
		t.Fatalf("expected readonly root error, got %v", err)
	}

	// Symlink (internal and external) -> rejected.
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err == nil {
		if _, err := c.Chmod(ctx, ChmodRequest{Path: link, ReadOnly: &roTrue}); err == nil {
			t.Fatal("expected symlink chmod to fail")
		}
	}
}

func TestChmodRoundTripOSAndLoopback(t *testing.T) {
	ctx := context.Background()
	_, ts, dir := newLocal(t, true)
	defer ts.Close()
	c := localClient(ts)

	file := filepath.Join(dir, "app.sh")
	if err := os.WriteFile(file, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(dir, "folder")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ro := false
		_, _ = c.Chmod(ctx, ChmodRequest{Path: file, ReadOnly: &ro})
		_, _ = c.Chmod(ctx, ChmodRequest{Path: sub, ReadOnly: &ro})
		if runtime.GOOS != "windows" {
			_ = os.Chmod(file, 0o644)
			_ = os.Chmod(sub, 0o755)
		}
	})

	if runtime.GOOS == "windows" {
		roTrue := true
		roFalse := false
		ent, err := c.Chmod(ctx, ChmodRequest{Path: file, ReadOnly: &roTrue})
		if err != nil {
			t.Fatal(err)
		}
		if !ent.ReadOnly {
			t.Fatalf("expected file ReadOnly=true after chmod, got %+v", ent)
		}
		ent, err = c.Chmod(ctx, ChmodRequest{Path: sub, ReadOnly: &roTrue})
		if err != nil {
			t.Fatal(err)
		}
		if !ent.ReadOnly {
			t.Fatalf("expected dir ReadOnly=true after chmod, got %+v", ent)
		}
		ent, err = c.Chmod(ctx, ChmodRequest{Path: file, ReadOnly: &roFalse})
		if err != nil {
			t.Fatal(err)
		}
		if ent.ReadOnly {
			t.Fatalf("expected file ReadOnly=false after chmod, got %+v", ent)
		}
		ent, err = c.Chmod(ctx, ChmodRequest{Path: sub, ReadOnly: &roFalse})
		if err != nil {
			t.Fatal(err)
		}
		if ent.ReadOnly {
			t.Fatalf("expected dir ReadOnly=false after chmod, got %+v", ent)
		}
	} else {
		m750 := uint32(0o750)
		ent, err := c.Chmod(ctx, ChmodRequest{Path: file, Mode: &m750})
		if err != nil {
			t.Fatal(err)
		}
		if ent.Perm&0o777 != 0o750 || ent.ReadOnly {
			t.Fatalf("expected 0750 writable, got %+v", ent)
		}
		m444 := uint32(0o444)
		ent, err = c.Chmod(ctx, ChmodRequest{Path: file, Mode: &m444})
		if err != nil {
			t.Fatal(err)
		}
		if ent.Perm&0o777 != 0o444 || !ent.ReadOnly {
			t.Fatalf("expected 0444 readOnly, got %+v", ent)
		}
		m644 := uint32(0o644)
		ent, err = c.Chmod(ctx, ChmodRequest{Path: file, Mode: &m644})
		if err != nil {
			t.Fatal(err)
		}
		if ent.Perm&0o777 != 0o644 || ent.ReadOnly {
			t.Fatalf("expected 0644 writable, got %+v", ent)
		}
	}

	// Cross-node forwarding over Loopback.
	alphaDir := t.TempDir()
	gammaDir := t.TempDir()
	alphaFile := filepath.Join(alphaDir, "remote.txt")
	gammaFile := filepath.Join(gammaDir, "locked.txt")
	if err := os.WriteFile(alphaFile, []byte("remote"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gammaFile, []byte("locked"), 0o644); err != nil {
		t.Fatal(err)
	}
	lb, err := StartLoopback("ada@example.com", 4096, []LoopSpec{
		{ID: "alpha", Read: []string{alphaDir}, Write: []string{alphaDir}, OS: "macos"},
		{ID: "gamma", Read: []string{gammaDir}, OS: "linux"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer lb.Close()
	hts := httptest.NewServer(lb.Handler())
	defer hts.Close()
	lc := NewClient(hts.URL)
	lc.Token = lb.Token

	t.Cleanup(func() {
		ro := false
		_, _ = lc.Chmod(ctx, ChmodRequest{Node: "alpha", Path: alphaFile, ReadOnly: &ro})
	})

	info, err := lc.Info(ctx, "alpha")
	if err != nil {
		t.Fatal(err)
	}
	if info.OS != "macos" {
		t.Fatalf("alpha Info.OS = %q, want macos", info.OS)
	}

	roTrue := true
	ent, err := lc.Chmod(ctx, ChmodRequest{Node: "alpha", Path: alphaFile, ReadOnly: &roTrue})
	if err != nil {
		t.Fatal(err)
	}
	if !ent.ReadOnly {
		t.Fatalf("expected forwarded chmod ReadOnly=true, got %+v", ent)
	}
	if _, err := lc.Chmod(ctx, ChmodRequest{Node: "gamma", Path: gammaFile, ReadOnly: &roTrue}); err == nil {
		t.Fatal("expected forwarded chmod on read-only node gamma to fail")
	}
}
