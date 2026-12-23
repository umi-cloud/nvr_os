package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

type fakeFileInfo struct{ dir bool }

func (f fakeFileInfo) Name() string       { return "browser" }
func (f fakeFileInfo) Size() int64        { return 1 }
func (f fakeFileInfo) Mode() os.FileMode  { return 0o755 }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }

func TestBuildAppWindowArgs(t *testing.T) {
	args := buildAppWindowArgs("http://127.0.0.1:18090", "/tmp/profile")
	for _, want := range []string{
		"--app=http://127.0.0.1:18090",
		"--user-data-dir=/tmp/profile",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-extensions",
		"--disable-background-mode",
		"--start-maximized",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("missing arg %q in %v", want, args)
		}
	}
}

func TestFindAppBrowserPriorityAndFallback(t *testing.T) {
	stat := func(path string) (os.FileInfo, error) {
		if path == "/opt/chrome" {
			return fakeFileInfo{}, nil
		}
		return nil, os.ErrNotExist
	}
	lookPath := func(name string) (string, error) {
		if name == "chromium" {
			return "/usr/bin/chromium", nil
		}
		return "", errors.New("not found")
	}

	got := findAppBrowser([]string{"/opt/edge", "/opt/chrome"}, stat, lookPath)
	if got != "/opt/chrome" {
		t.Fatalf("got %q, want /opt/chrome", got)
	}

	got = findAppBrowser([]string{"/opt/missing"}, stat, lookPath)
	if got != "/usr/bin/chromium" {
		t.Fatalf("fallback LookPath got %q, want /usr/bin/chromium", got)
	}
}

func TestShouldShutdownAfterWindowExit(t *testing.T) {
	if shouldShutdownAfterWindowExit(500*time.Millisecond, nil) {
		t.Fatal("fast exit (<2s) should not shutdown server")
	}
	if !shouldShutdownAfterWindowExit(5*time.Second, errors.New("exit status 1")) {
		t.Fatal("normal lifetime exit with non-zero Edge/Chrome exit code should still shutdown server")
	}
	if !shouldShutdownAfterWindowExit(3*time.Second, nil) {
		t.Fatal("normal standalone window close should trigger graceful shutdown")
	}
}

func TestCleanupStaleUIProfiles(t *testing.T) {
	tmp := t.TempDir()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	oldDir := filepath.Join(tmp, "factory-pc-ui-old")
	freshDir := filepath.Join(tmp, "factory-pc-ui-fresh")
	otherDir := filepath.Join(tmp, "other-app-old")
	for _, d := range []string{oldDir, freshDir, otherDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := now.Add(-48 * time.Hour)
	freshTime := now.Add(-1 * time.Hour)
	_ = os.Chtimes(oldDir, oldTime, oldTime)
	_ = os.Chtimes(otherDir, oldTime, oldTime)
	_ = os.Chtimes(freshDir, freshTime, freshTime)

	cleanupStaleUIProfiles(tmp, 24*time.Hour, now)

	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("expected stale profile dir removed, stat err=%v", err)
	}
	if _, err := os.Stat(freshDir); err != nil {
		t.Fatalf("fresh profile dir should be kept: %v", err)
	}
	if _, err := os.Stat(otherDir); err != nil {
		t.Fatalf("unrelated dir should be kept: %v", err)
	}
}
