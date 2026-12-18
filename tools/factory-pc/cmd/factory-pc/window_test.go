package main

import (
	"errors"
	"os"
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
	if shouldShutdownAfterWindowExit(5*time.Second, errors.New("crash")) {
		t.Fatal("non-zero browser exit should not silently kill server")
	}
	if !shouldShutdownAfterWindowExit(3*time.Second, nil) {
		t.Fatal("normal standalone window close should trigger graceful shutdown")
	}
}
