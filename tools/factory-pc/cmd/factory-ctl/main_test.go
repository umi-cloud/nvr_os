package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunPowerActionSystemdDetectAndFallback(t *testing.T) {
	t.Run("uses systemctl when /run/systemd/system exists", func(t *testing.T) {
		var gotName string
		var gotArgs []string
		err := runPowerAction("poweroff",
			func() bool { return true },
			func(file string) (string, error) {
				if file == "systemctl" {
					return "/usr/bin/systemctl", nil
				}
				return "", errors.New("not found")
			},
			func(name string, args ...string) error {
				gotName = name
				gotArgs = args
				return nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotName != "/usr/bin/systemctl" || len(gotArgs) != 1 || gotArgs[0] != "poweroff" {
			t.Fatalf("unexpected command: %s %v", gotName, gotArgs)
		}
	})

	t.Run("falls back to /sbin when systemctl fails", func(t *testing.T) {
		var calls []string
		err := runPowerAction("poweroff",
			func() bool { return true },
			func(file string) (string, error) {
				if file == "systemctl" {
					return "/usr/bin/systemctl", nil
				}
				return "", errors.New("missing")
			},
			func(name string, args ...string) error {
				calls = append(calls, name)
				if name == "/usr/bin/systemctl" {
					return errors.New("dbus unavailable")
				}
				return nil
			},
		)
		if err != nil {
			t.Fatalf("expected fallback to succeed, got %v", err)
		}
		if len(calls) != 2 || calls[0] != "/usr/bin/systemctl" || calls[1] != "/sbin/poweroff" {
			t.Fatalf("unexpected call sequence: %v", calls)
		}
	})

	t.Run("skips systemctl when /run/systemd/system absent even if binary in PATH", func(t *testing.T) {
		var gotName string
		err := runPowerAction("reboot",
			func() bool { return false },
			func(file string) (string, error) {
				if file == "systemctl" {
					return "/usr/bin/systemctl", nil
				}
				return "", errors.New("missing")
			},
			func(name string, args ...string) error {
				gotName = name
				return nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotName != "/sbin/reboot" {
			t.Fatalf("non-systemd must call /sbin/reboot directly, got %q", gotName)
		}
	})

	t.Run("rejects unknown action", func(t *testing.T) {
		if err := runPowerAction("halt",
			func() bool { return false },
			func(string) (string, error) { return "", nil },
			func(string, ...string) error { return nil },
		); err == nil {
			t.Fatal("expected error for unsupported action")
		}
	})
}

func TestRunAgentServerWaitsForPowerActionBeforeExit(t *testing.T) {
	t.Run("executes poweroff before Serve returns even if SIGTERM races", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		finishCh := make(chan string, 1)

		var powerCalled atomic.Value
		execPower := func(action string) error {
			time.Sleep(20 * time.Millisecond)
			powerCalled.Store(action)
			return nil
		}

		done := make(chan error, 1)
		go func() {
			done <- runAgentServer(ctx, stop, ln, http.NotFoundHandler(), finishCh, 10*time.Millisecond, 20*time.Millisecond, execPower)
		}()

		finishCh <- "poweroff"
		time.Sleep(15 * time.Millisecond)
		stop()

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("runAgentServer returned error: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("runAgentServer did not exit in time")
		}
		if got, _ := powerCalled.Load().(string); got != "poweroff" {
			t.Fatalf("expected poweroff to complete before exit, got %q", got)
		}
	})

	t.Run("action none closes listener and exits 0 without power command", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(context.Background())
		finishCh := make(chan string, 1)
		var powerCount atomic.Int32

		done := make(chan error, 1)
		go func() {
			done <- runAgentServer(ctx, stop, ln, http.NotFoundHandler(), finishCh, 10*time.Millisecond, 10*time.Millisecond, func(string) error {
				powerCount.Add(1)
				return nil
			})
		}()

		finishCh <- "none"
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("runAgentServer returned error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("runAgentServer did not exit on action=none")
		}
		if powerCount.Load() != 0 {
			t.Fatalf("expected 0 power calls on action=none, got %d", powerCount.Load())
		}
	})
}
