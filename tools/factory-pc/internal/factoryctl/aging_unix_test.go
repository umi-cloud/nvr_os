//go:build unix

package factoryctl

import (
	"context"
	"os"
	"testing"
	"time"

	"factory-pc/internal/proto"
)

func TestAgingRealOSRunnerStartsAndStopsCleanly(t *testing.T) {
	paths, _ := writeTestFixture(t, "rv1126b-sata", "nvr-os", sampleNVRYAML)
	ctrl, err := NewController(paths)
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	ctrl.Cfg.Aging.Loads = []AgingLoadConfig{
		{
			Name:            "fast",
			Cmd:             []string{"/bin/sh", "-c", "sleep 0.05"},
			Workers:         2,
			RoundTimeoutSec: 5,
			StallTimeoutSec: 10,
		},
		{
			Name:            "slow",
			Cmd:             []string{"/bin/sh", "-c", "sleep 0.08"},
			Workers:         1,
			RoundTimeoutSec: 5,
			StallTimeoutSec: 10,
		},
	}
	v := &memVendor{ready: true, stage: "pcba-pass", sn: "SZNVRN0000000001"}
	ctrl.Vendor = v
	ctrl.Runner = OSRunner{}
	ctrl.IsMountedFn = func(string) bool { return true }
	ctrl.ReadMaxTempFn = func() (int, error) { return 48, nil }

	err = ctrl.Aging(context.Background(), AgingRunOptions{
		TargetDuration:     300 * time.Millisecond,
		CheckpointFirst:    120 * time.Millisecond,
		CheckpointInterval: 120 * time.Millisecond,
		PollInterval:       50 * time.Millisecond,
		KillGrace:          200 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("real OSRunner aging must PASS without cmd.Cancel error or false FAIL, got: %v", err)
	}
	if v.stage != "aging-pass" {
		t.Fatalf("expected stage=aging-pass, got %q", v.stage)
	}
	if _, err := os.Stat(paths.AgingFailFile()); !os.IsNotExist(err) {
		t.Fatal("real OSRunner healthy aging must not leave aging-fail.json")
	}
	raw, err := os.ReadFile(paths.AgingResultFile())
	if err != nil {
		t.Fatalf("read aging.json: %v", err)
	}
	ag, ok := proto.ParsePersistedAgingJSON(string(raw))
	if !ok || ag.Status != "pass" || len(ag.Loads) != 3 {
		t.Fatalf("expected 3 passed loads (fast1, fast2, long), got ok=%v ag=%+v", ok, ag)
	}
	for _, ld := range ag.Loads {
		if ld.Status != "pass" {
			t.Fatalf("expected load %s pass, got %+v", ld.Name, ld)
		}
		if (ld.Name == "fast1" || ld.Name == "fast2") && ld.Rounds < 1 {
			t.Fatalf("expected fast worker %s rounds >= 1, got %+v", ld.Name, ld)
		}
	}
}
