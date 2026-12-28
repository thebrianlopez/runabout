package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestYtdlpCookieArgs(t *testing.T) {
	if a := append(cookieArgsFor(""), "--print-json", "u"); slices.Contains(a, "--cookies") {
		t.Fatalf("cookies flag present when empty: %v", a)
	}
	a := append(cookieArgsFor("/tmp/c.txt"), "--print-json", "u")
	i := slices.Index(a, "--cookies")
	if i < 0 || a[i+1] != "/tmp/c.txt" {
		t.Fatalf("bad args: %v", a)
	}
	if slices.Contains(a, "-j") || slices.Contains(a, "--dump-json") {
		t.Fatalf("cookies must not co-occur with dump-json: %v", a)
	}
}

func TestYtdlpCookiesCheck(t *testing.T) {
	if c := ytdlpCookiesCheck(""); c.Status != statusWarn {
		t.Errorf("unset: %v", c.Status)
	}
	if c := ytdlpCookiesCheck("/nonexistent/x"); c.Status != statusWarn {
		t.Errorf("missing: %v", c.Status)
	}
	f := filepath.Join(t.TempDir(), "c.txt")
	os.WriteFile(f, []byte("x"), 0o600)
	if c := ytdlpCookiesCheck(f); c.Status != statusOK {
		t.Errorf("present: %v", c.Status)
	}
}
