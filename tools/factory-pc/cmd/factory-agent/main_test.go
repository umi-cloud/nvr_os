package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunPowerActionSystemctlAndFallback(t *testing.T) {
	t.Run("prefers systemctl when available", func(t *testing.T) {
		var gotName string
		var gotArgs []string
		err := runPowerAction("poweroff",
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

	t.Run("falls back to /sbin/reboot without systemctl", func(t *testing.T) {
		var gotName string
		var gotArgs []string
		err := runPowerAction("reboot",
			func(string) (string, error) { return "", errors.New("missing") },
			func(name string, args ...string) error {
				gotName = name
				gotArgs = args
				return nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotName != "/sbin/reboot" || len(gotArgs) != 0 {
			t.Fatalf("unexpected fallback command: %s %v", gotName, gotArgs)
		}
	})

	t.Run("propagates command error", func(t *testing.T) {
		wantErr := errors.New("permission denied")
		err := runPowerAction("poweroff",
			func(string) (string, error) { return "", errors.New("missing") },
			func(string, ...string) error { return wantErr },
		)
		if !errors.Is(err, wantErr) {
			t.Fatalf("expected error %v, got %v", wantErr, err)
		}
	})

	t.Run("rejects unknown action", func(t *testing.T) {
		if err := runPowerAction("halt",
			func(string) (string, error) { return "", nil },
			func(string, ...string) error { return nil },
		); err == nil {
			t.Fatal("expected error for unsupported action")
		}
	})
}

func TestReadFactoryConfKey(t *testing.T) {
	conf := strings.Join([]string{
		"# comment line",
		`PLAIN_KEY=alpha # inline comment`,
		`QUOTED_KEY="beta#notcomment"`,
		`SINGLE_KEY='gamma'`,
		`export EXPORT_KEY="delta-export"`,
		`export EXPORT_PLAIN=epsilon`,
		`: "${DEFAULT_KEY:=zeta-default}"`,
		`: "${DASH_KEY:-eta-dash}" # comment`,
		`: ${BARE_KEY:=theta-bare}`,
		`OVERRIDE_KEY="first"`,
		`: "${OVERRIDE_KEY:=should-not-override}"`,
		`: "${LATER_WINS:=initial}"`,
		`export LATER_WINS="final-val"`,
	}, "\n")
	p := filepath.Join(t.TempDir(), "factory.conf")
	if err := os.WriteFile(p, []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := map[string]string{
		"PLAIN_KEY":    "alpha",
		"QUOTED_KEY":   "beta#notcomment",
		"SINGLE_KEY":   "gamma",
		"EXPORT_KEY":   "delta-export",
		"EXPORT_PLAIN": "epsilon",
		"DEFAULT_KEY":  "zeta-default",
		"DASH_KEY":     "eta-dash",
		"BARE_KEY":     "theta-bare",
		"OVERRIDE_KEY": "first",
		"LATER_WINS":   "final-val",
		"MISSING_KEY":  "",
	}
	for k, want := range cases {
		if got := readFactoryConfKey(p, k); got != want {
			t.Errorf("readFactoryConfKey(%q) = %q, want %q", k, got, want)
		}
	}
}
