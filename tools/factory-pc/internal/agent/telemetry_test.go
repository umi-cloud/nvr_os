package agent

import (
	"os"
	"testing"
)

func TestParsePersistedAgingJSONDualOS(t *testing.T) {
	// nvr-os 格式
	nvrRaw := `{"aging":"PASS","seconds":7200,"max_temp":68,"time":"2026-12-13T05:00:00Z"}`
	ag, ok := ParsePersistedAgingJSON(nvrRaw)
	if !ok || ag.Status != "pass" || ag.ElapsedS != 7200 || ag.MaxTempC != 68 || ag.FinishedAt != "2026-12-13T05:00:00Z" {
		t.Fatalf("unexpected nvr-os aging parse: ok=%v ag=%+v", ok, ag)
	}

	// ipc-os 格式
	ipcRaw := `{"status":"pass","minutes":120,"max_temp_c":64,"ddr_rounds":8,"npu_rounds":200,"finished_at":"2026-12-13T06:00:00Z"}`
	ag, ok = ParsePersistedAgingJSON(ipcRaw)
	if !ok || ag.Status != "pass" || ag.ElapsedS != 7200 || ag.MaxTempC != 64 || len(ag.Loads) != 2 {
		t.Fatalf("unexpected ipc-os aging parse: ok=%v ag=%+v", ok, ag)
	}
}

func TestCollectAgingProgressAndDeviceTelemetry(t *testing.T) {
	files := map[string]string{
		"/proc/sys/kernel/osrelease":         "6.1.172\n",
		"/etc/os-release":                    "BOARD=\"rv1126b-sata\"\nFW_VERSION=\"3.0.1-rc.2\"\n",
		"/proc/cmdline":                      "console=ttyFIQ0 android_slotsufix=_a rootwait\n",
		"/proc/uptime":                       "1234.56 4567.89\n",
		"/proc/meminfo":                      "MemTotal:        4045824 kB\n",
		DefaultAgingProgressFile:             `{"status":"running","elapsed_s":2700,"target_s":7200,"temp_c":61,"max_temp_c":65,"limit_temp_c":85,"loads":[{"name":"ddr1","rounds":3,"status":"running"},{"name":"npu","rounds":120,"status":"running"}]}`,
		DefaultQCFailFile:                    "mic audio check failed\n",
		DefaultAutoLogFile:                   "line1\nline2\nline3\n",
	}
	srv, err := NewServer(Options{
		ReadFile: func(p string) ([]byte, error) {
			if v, ok := files[p]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		},
	})
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	dev := srv.collectDeviceInfo()
	if dev.Kernel != "6.1.172" || dev.FWVersion != "3.0.1-rc.2" || dev.Slot != "a" || dev.UptimeS != 1234 || dev.MemTotalMB != 3951 {
		t.Fatalf("unexpected DeviceInfo: %+v", dev)
	}
	ag := srv.collectAgingStatus("aging")
	if ag.Status != "running" || ag.ElapsedS != 2700 || ag.TargetS != 7200 || ag.TempC != 61 || ag.MaxTempC != 65 || len(ag.Loads) != 2 {
		t.Fatalf("unexpected AgingStatus: %+v", ag)
	}
	if logOut := srv.readRecentLog(); logOut != "line1\nline2\nline3" {
		t.Fatalf("unexpected recent_log: %q", logOut)
	}
}
