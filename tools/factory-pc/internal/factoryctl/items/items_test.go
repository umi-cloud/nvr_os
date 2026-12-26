package items

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type stubRunner struct {
	fn func(ctx context.Context, name string, args ...string) (string, string, error)
}

func (s stubRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	if s.fn != nil {
		return s.fn(ctx, name, args...)
	}
	return "", "", nil
}

func TestBuiltinItemsBoardDDRThermalWatchdogRTC(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "run")
	_ = os.MkdirAll(filepath.Join(root, "etc", "nvr"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "proc", "device-tree", "i2c@0", "rk801@1c"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "sys", "class", "thermal", "thermal_zone0"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "sys", "devices", "system", "cpu", "cpufreq", "policy0"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "sys", "devices", "system", "cpu", "cpufreq", "policy4"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "sys", "class", "rtc", "rtc0"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "sys", "class", "watchdog", "watchdog0"), 0o755)
	_ = os.MkdirAll(runDir, 0o755)

	boardFile := filepath.Join(root, "etc", "nvr", "board")
	_ = os.WriteFile(boardFile, []byte("rv1126b-sata\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "proc", "device-tree", "i2c@0", "rk801@1c", "compatible"), []byte("rockchip,rk801\x00"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "proc", "meminfo"), []byte("MemTotal:        4045824 kB\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "sys", "class", "thermal", "thermal_zone0", "temp"), []byte("45000\n"), 0o644)
	for _, pol := range []string{"policy0", "policy4"} {
		d := filepath.Join(root, "sys", "devices", "system", "cpu", "cpufreq", pol)
		_ = os.WriteFile(filepath.Join(d, "scaling_governor"), []byte("schedutil\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d, "scaling_cur_freq"), []byte("1800000\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d, "scaling_max_freq"), []byte("1800000\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d, "cpuinfo_max_freq"), []byte("1800000\n"), 0o644)
	}
	_ = os.WriteFile(filepath.Join(root, "sys", "class", "rtc", "rtc0", "name"), []byte("rockchip-rtc ff100000.rtc\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "sys", "class", "rtc", "rtc0", "since_epoch"), []byte("1767300000\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "sys", "class", "watchdog", "watchdog0", "state"), []byte("inactive\n"), 0o644)

	env := &Env{
		Spec: Spec{
			Board:                  "rv1126b-sata",
			DDRMinMB:               3800,
			ThermalMaxC:            80,
			PMICCompatiblePatterns: []string{"rockchip,rk801", "rockchip,rk809"},
			HasRTCBattery:          true,
			RTC:                    &RTCSpec{Dev: "rtc0", Drivers: []string{"rockchip-rtc"}, MinEpoch: 1767225600, TickWaitSec: 2},
			Watchdog:               &WatchdogSpec{SysfsState: "/sys/class/watchdog/watchdog0/state", ExpectActive: true},
		},
		BoardFile: boardFile,
		RunDir:    runDir,
		RootDir:   root,
		Sleep:     func(context.Context, time.Duration) error { return nil },
		Now:       func() time.Time { return time.Unix(1767300002, 0) },
	}

	// 1. board 匹配 + PMIC 匹配
	if r := env.RunPCBAItem(context.Background(), "board"); !r.Pass || !strings.Contains(r.Msg, "rockchip,rk801") {
		t.Fatalf("board item failed: %+v", r)
	}
	// 2. ddr 校验
	if r := env.RunPCBAItem(context.Background(), "ddr"); !r.Pass || !strings.Contains(r.Msg, "3951MB") {
		t.Fatalf("ddr item failed: %+v", r)
	}
	// 3. thermal 遍历全部大小核 policy* 并恢复原 governor
	if r := env.RunPCBAItem(context.Background(), "thermal"); !r.Pass || !strings.Contains(r.Msg, "policy0") || !strings.Contains(r.Msg, "policy4") {
		t.Fatalf("thermal multi-policy failed: %+v", r)
	}
	for _, pol := range []string{"policy0", "policy4"} {
		gov, _ := os.ReadFile(filepath.Join(root, "sys", "devices", "system", "cpu", "cpufreq", pol, "scaling_governor"))
		if strings.TrimSpace(string(gov)) != "schedutil" {
			t.Fatalf("%s governor not restored: %q", pol, string(gov))
		}
	}
	// 4. rtc QC 模式检测到 rtc-boot-epoch < min_epoch（死电池被校时覆盖场景）必须拦截 FAIL
	_ = os.WriteFile(filepath.Join(runDir, "rtc-boot-epoch"), []byte("1500000000\n"), 0o644)
	if r := env.RunQCItem(context.Background(), "rtc", "SN1"); r.Pass || !strings.Contains(r.Msg, "boot_epoch") {
		t.Fatalf("rtc QC must catch dead battery via rtc-boot-epoch: %+v", r)
	}
	// 5. rtc 正常走时（tick 2s 增长 +2s）通过
	_ = os.WriteFile(filepath.Join(runDir, "rtc-boot-epoch"), []byte("1767300000\n"), 0o644)
	rtcReads := 0
	env.ReadFile = func(p string) ([]byte, error) {
		if strings.HasSuffix(p, "since_epoch") {
			rtcReads++
			if rtcReads == 1 {
				return []byte("1767300000\n"), nil
			}
			return []byte("1767300002\n"), nil
		}
		return os.ReadFile(p)
	}
	if r := env.RunQCItem(context.Background(), "rtc", "SN1"); !r.Pass {
		t.Fatalf("rtc QC ticking expected PASS, got: %+v", r)
	}
}

func TestBuiltinUSB2MinPortsAndNPUMultiCoreAndIPCQCArgs(t *testing.T) {
	root := t.TempDir()
	// 模拟 1 个 USB2 盘，但板型要求 min_ports: 2 -> 必须 FAIL（拦单坏口）
	usbDev := filepath.Join(root, "sys", "devices", "usb1", "1-1")
	_ = os.MkdirAll(usbDev, 0o755)
	_ = os.WriteFile(filepath.Join(usbDev, "speed"), []byte("480\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "sys", "block", "sda"), 0o755)
	_ = os.Symlink(usbDev, filepath.Join(root, "sys", "block", "sda", "device"))

	var npuArgs [][]string
	_ = os.MkdirAll(filepath.Join(root, "usr", "local", "lib", "factory-ctl"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "usr", "local", "lib", "factory-ctl", "npu-check"), []byte("#!/bin/sh\n"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "usr", "local", "lib", "factory-ctl", "model.rknn"), []byte("rknn"), 0o644)

	env := &Env{
		Spec: Spec{
			Board: "rv1126b-sata",
			USB2:  &USBSpec{MinPorts: 2, MinReadMbps: 15},
			NPU:   &NPUSpec{Bin: "/usr/local/lib/factory-ctl/npu-check", Model: "/usr/local/lib/factory-ctl/model.rknn", CoreCount: 3, Loops: 10},
		},
		RootDir: root,
		ReadBlockMB: func(context.Context, string, int) (int, error) {
			return 28, nil
		},
		Runner: stubRunner{fn: func(_ context.Context, _ string, args ...string) (string, string, error) {
			npuArgs = append(npuArgs, append([]string(nil), args...))
			return "10 runs identical, hash 1234, avg 2.1ms", "", nil
		}},
	}

	// 1 盘 < min_ports(2) -> FAIL
	if r := env.RunPCBAItem(context.Background(), "usb"); r.Pass {
		t.Fatalf("usb with 1 disk when min_ports=2 must FAIL: %+v", r)
	}
	// 插入第 2 盘 -> PASS
	_ = os.MkdirAll(filepath.Join(root, "sys", "block", "sdb"), 0o755)
	_ = os.Symlink(usbDev, filepath.Join(root, "sys", "block", "sdb", "device"))
	if r := env.RunPCBAItem(context.Background(), "usb"); !r.Pass || !strings.Contains(r.Msg, "2/2") {
		t.Fatalf("usb with 2 disks expected PASS, got: %+v", r)
	}

	// NPU 3 核逐核轮测（core_mask=1,2,4）
	if r := env.RunPCBAItem(context.Background(), "npu"); !r.Pass || len(npuArgs) != 3 {
		t.Fatalf("3-core NPU expected 3 calls, got r=%+v calls=%v", r, npuArgs)
	}
	if npuArgs[0][len(npuArgs[0])-1] != "1" || npuArgs[1][len(npuArgs[1])-1] != "2" || npuArgs[2][len(npuArgs[2])-1] != "4" {
		t.Fatalf("unexpected core masks: %v", npuArgs)
	}

	// IPC factory-qc 全参数能力化构造
	qcArgs := BuildIPCQCArgs(IPCQCSpec{
		Bin:          "/usr/local/lib/factory-ctl/factory-qc",
		TimeoutSec:   300,
		HasDisplay:   false,
		HasSensor:    true,
		SensorDriver: "gc4693",
		SensorWidth:  2560,
		SensorHeight: 1440,
		SensorFormat: "SGRBG10",
		HasAudio:     true,
		AudioRMSMin:  200,
		HasMotor:     false,
		HasIRCut:     true,
		IRCutGPIOs:   []int{186, 187},
		HasLEDs:      true,
		LEDNames:     []string{"blue", "red"},
		KeyMode:      "none",
	}, "all", "SZNVRB0000000001", "rv1126b-bullet", "/run/factory-ctl/qc.json")
	joined := strings.Join(qcArgs, " ")
	for _, want := range []string{
		"--mode all", "--has-display 0", "--has-motor 0", "--key-mode none",
		"--sensor-driver gc4693", "--sensor-size 2560x1440", "--ircut-gpios 186,187", "--led-names blue,red",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("BuildIPCQCArgs missing %q in %q", want, joined)
		}
	}
}
