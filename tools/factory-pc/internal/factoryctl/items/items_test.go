package items

import (
	"context"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

type stubRunner struct {
	fn    func(ctx context.Context, name string, args ...string) (string, string, error)
	envFn func(ctx context.Context, extraEnv []string, name string, args ...string) (string, string, error)
}

func (s stubRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	if s.fn != nil {
		return s.fn(ctx, name, args...)
	}
	return "", "", nil
}

func (s stubRunner) RunWithEnv(ctx context.Context, extraEnv []string, name string, args ...string) (string, string, error) {
	if s.envFn != nil {
		return s.envFn(ctx, extraEnv, name, args...)
	}
	return s.Run(ctx, name, args...)
}

func TestBuiltinItemsBoardSymlinkDDRThermalWatchdogRTC(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "run")
	dtBase := filepath.Join(root, "sys", "firmware", "devicetree", "base")
	_ = os.MkdirAll(filepath.Join(root, "etc", "nvr"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "proc"), 0o755)
	_ = os.MkdirAll(filepath.Join(dtBase, "i2c@0", "rk809@20"), 0o755)
	_ = os.MkdirAll(filepath.Join(dtBase, "i2c@0", "rk801@1c"), 0o755)
	// P0-1：真实复现 Linux /proc/device-tree -> /sys/firmware/devicetree/base 软链
	if err := os.Symlink(dtBase, filepath.Join(root, "proc", "device-tree")); err != nil {
		t.Fatal(err)
	}
	// disabled 节点必须跳过；仅匹配精确 \x00 分隔 compatible
	_ = os.WriteFile(filepath.Join(dtBase, "i2c@0", "rk809@20", "status"), []byte("disabled\x00"), 0o644)
	_ = os.WriteFile(filepath.Join(dtBase, "i2c@0", "rk809@20", "compatible"), []byte("rockchip,rk809\x00"), 0o644)
	_ = os.WriteFile(filepath.Join(dtBase, "i2c@0", "rk801@1c", "status"), []byte("okay\x00"), 0o644)
	_ = os.WriteFile(filepath.Join(dtBase, "i2c@0", "rk801@1c", "compatible"), []byte("vendor,foo\x00rockchip,rk801\x00"), 0o644)

	_ = os.MkdirAll(filepath.Join(root, "sys", "class", "thermal", "thermal_zone0"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "sys", "class", "thermal", "thermal_zone1"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "sys", "devices", "system", "cpu", "cpufreq", "policy0"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "sys", "devices", "system", "cpu", "cpufreq", "policy4"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "sys", "class", "rtc", "rtc0"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "sys", "class", "watchdog", "watchdog0"), 0o755)
	_ = os.MkdirAll(runDir, 0o755)

	boardFile := filepath.Join(root, "etc", "nvr", "board")
	_ = os.WriteFile(boardFile, []byte("rv1126b-sata\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "proc", "meminfo"), []byte("MemTotal:        4045824 kB\n"), 0o644)
	// P1-5：混入 THERMAL_TEMP_INVALID(-274000) 时应剔除并取有效 zone1(45000)
	_ = os.WriteFile(filepath.Join(root, "sys", "class", "thermal", "thermal_zone0", "temp"), []byte("-274000\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "sys", "class", "thermal", "thermal_zone1", "temp"), []byte("45000\n"), 0o644)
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
			PMICCompatiblePatterns: []string{"rockchip,rk809", "rockchip,rk801"},
			HasRTCBattery:          true,
			RTC:                    &RTCSpec{Dev: "rtc0", Drivers: []string{"rockchip-rtc"}, MinEpoch: 1767225600, TickWaitSec: 2},
			Watchdog:               &WatchdogSpec{SysfsState: "/sys/class/watchdog/watchdog0/state", ExpectActive: true},
			TF:                     &TFSpec{Required: false},
		},
		BoardFile: boardFile,
		RunDir:    runDir,
		RootDir:   root,
		Sleep:     func(context.Context, time.Duration) error { return nil },
		Now:       func() time.Time { return time.Unix(1767300002, 0) },
	}

	// 1. board 经 /proc/device-tree 软链跳过 disabled rk809，精确命中 okay rk801
	if r := env.RunPCBAItem(context.Background(), "board"); !r.Pass || !strings.Contains(r.Msg, "rockchip,rk801") {
		t.Fatalf("board item failed: %+v", r)
	}
	// 精确 compatible 校验：若仅剩子串匹配 "rockchip,rk801-sub" 不可误通过
	_ = os.WriteFile(filepath.Join(dtBase, "i2c@0", "rk801@1c", "compatible"), []byte("rockchip,rk801-sub\x00"), 0o644)
	if r := env.RunPCBAItem(context.Background(), "board"); r.Pass {
		t.Fatalf("board item must reject non-exact compatible substring: %+v", r)
	}
	_ = os.WriteFile(filepath.Join(dtBase, "i2c@0", "rk801@1c", "compatible"), []byte("rockchip,rk801\x00"), 0o644)

	// 2. ddr 校验
	if r := env.RunPCBAItem(context.Background(), "ddr"); !r.Pass || !strings.Contains(r.Msg, "3951MB") {
		t.Fatalf("ddr item failed: %+v", r)
	}
	// 3. thermal 遍历全部大小核 policy* 并恢复原 governor，同时剔除 -274000 无效传感器
	if r := env.RunPCBAItem(context.Background(), "thermal"); !r.Pass || !strings.Contains(r.Msg, "45C") || !strings.Contains(r.Msg, "policy0") || !strings.Contains(r.Msg, "policy4") {
		t.Fatalf("thermal multi-policy failed: %+v", r)
	}
	for _, pol := range []string{"policy0", "policy4"} {
		gov, _ := os.ReadFile(filepath.Join(root, "sys", "devices", "system", "cpu", "cpufreq", pol, "scaling_governor"))
		if strings.TrimSpace(string(gov)) != "schedutil" {
			t.Fatalf("%s governor not restored: %q", pol, string(gov))
		}
	}
	// 全部 thermal_zone 均为无效值(-274000 / 0 / 250000)时 MaxTempC 必须报错
	_ = os.WriteFile(filepath.Join(root, "sys", "class", "thermal", "thermal_zone1", "temp"), []byte("0\n"), 0o644)
	if _, err := env.MaxTempC(); err == nil {
		t.Fatal("MaxTempC must fail when all thermal zones are invalid/<=0")
	}

	// 4. P0-4：可选 TF 未插卡应返回 Pass=true, Skip=false（不得污染 FullPass）
	if r := env.RunPCBAItem(context.Background(), "tf"); !r.Pass || r.Skip {
		t.Fatalf("optional absent TF must return Pass=true, Skip=false, got: %+v", r)
	}

	// 5. rtc QC 模式检测到 rtc-boot-epoch < min_epoch（死电池被校时覆盖场景）必须拦截 FAIL
	_ = os.WriteFile(filepath.Join(runDir, "rtc-boot-epoch"), []byte("1500000000\n"), 0o644)
	if r := env.RunQCItem(context.Background(), "rtc", "SN1"); r.Pass || !strings.Contains(r.Msg, "boot_epoch") {
		t.Fatalf("rtc QC must catch dead battery via rtc-boot-epoch: %+v", r)
	}
	// 6. rtc 正常走时（tick 2s 增长 +2s）通过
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

func TestBuiltinUSB2PortDedupFloatSpeedUSB3ExcludeSATAAndNPUMultiCore(t *testing.T) {
	root := t.TempDir()
	// P1-6：同一物理口（1-1）下双 LUN（sda + sdb）只能算 1 个口，不能绕过 min_ports=2
	hubDir := filepath.Join(root, "sys", "devices", "usb1")
	port1 := filepath.Join(hubDir, "1-1")
	port2 := filepath.Join(hubDir, "1-2")
	lowSpdPort := filepath.Join(hubDir, "1-3")
	sataBridge := filepath.Join(root, "sys", "devices", "usb2", "2-1")
	usb3Flash := filepath.Join(root, "sys", "devices", "usb2", "2-2")

	_ = os.MkdirAll(hubDir, 0o755)
	_ = os.WriteFile(filepath.Join(hubDir, "speed"), []byte("480\n"), 0o644)

	for _, d := range []struct {
		dir, vid, pid, spd string
	}{
		{port1, "0781", "5567", "480"},
		{port2, "0781", "5568", "480"},
		{lowSpdPort, "046d", "c077", "1.5"}, // 低速 1.5Mbps 设备，绝不能因 ParseInt 失败误爬到父 480M Hub
		{sataBridge, "152d", "0578", "5000"},
		{usb3Flash, "0951", "1666", "5000"},
	} {
		_ = os.MkdirAll(d.dir, 0o755)
		_ = os.WriteFile(filepath.Join(d.dir, "idVendor"), []byte(d.vid+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d.dir, "idProduct"), []byte(d.pid+"\n"), 0o644)
		_ = os.WriteFile(filepath.Join(d.dir, "speed"), []byte(d.spd+"\n"), 0o644)
	}

	// sda & sdb 同挂 port1（多 LUN 读卡器），sdc 挂低速 1.5M 设备
	_ = os.MkdirAll(filepath.Join(root, "sys", "block", "sda"), 0o755)
	_ = os.Symlink(port1, filepath.Join(root, "sys", "block", "sda", "device"))
	_ = os.MkdirAll(filepath.Join(root, "sys", "block", "sdb"), 0o755)
	_ = os.Symlink(port1, filepath.Join(root, "sys", "block", "sdb", "device"))
	_ = os.MkdirAll(filepath.Join(root, "sys", "block", "sdc"), 0o755)
	_ = os.Symlink(lowSpdPort, filepath.Join(root, "sys", "block", "sdc", "device"))
	// sdd 挂 JMS578 SATA 桥（5000M, vid=152d）
	_ = os.MkdirAll(filepath.Join(root, "sys", "block", "sdd"), 0o755)
	_ = os.Symlink(sataBridge, filepath.Join(root, "sys", "block", "sdd", "device"))

	var npuArgs [][]string
	_ = os.MkdirAll(filepath.Join(root, "usr", "local", "lib", "factory-ctl"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "usr", "local", "lib", "factory-ctl", "npu-check"), []byte("#!/bin/sh\n"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "usr", "local", "lib", "factory-ctl", "model.rknn"), []byte("rknn"), 0o644)

	env := &Env{
		Spec: Spec{
			Board: "rv1126b-sata",
			SATA:  &SATASpec{Mode: "jms578_uas", MinReadMbps: 60},
			USB2:  &USBSpec{MinPorts: 2, MinReadMbps: 15},
			USB3:  &USBSpec{MinPorts: 1, MinReadMbps: 30},
			NPU:   &NPUSpec{Bin: "/usr/local/lib/factory-ctl/npu-check", Model: "/usr/local/lib/factory-ctl/model.rknn", CoreCount: 3, Loops: 10},
		},
		RootDir: root,
		ReadBlockMB: func(context.Context, string, int) (int, error) {
			return 45, nil
		},
		Runner: stubRunner{fn: func(_ context.Context, _ string, args ...string) (string, string, error) {
			npuArgs = append(npuArgs, append([]string(nil), args...))
			return "3 cores x 10 runs identical, hash 1234, avg 2.1ms", "", nil
		}},
	}

	// 低速 1.5M 设备应解析为 1.5，不得爬父 480M Hub
	if spd := env.usbSpeedMbpsOf("sdc"); spd != 1.5 {
		t.Fatalf("expected sdc speed=1.5, got %v", spd)
	}
	// 多 LUN (sda+sdb 同挂 1-1) + 低速 sdc(1.5M) 合计仅 1 个 USB2 口 < min_ports(2) -> 必须 FAIL
	if r := env.RunPCBAItem(context.Background(), "usb"); r.Pass {
		t.Fatalf("multi-LUN on single port + 1.5M device must NOT satisfy min_ports=2: %+v", r)
	}
	// 第 2 个独立物理口 1-2 接入 sde -> 必须 PASS
	_ = os.MkdirAll(filepath.Join(root, "sys", "block", "sde"), 0o755)
	_ = os.Symlink(port2, filepath.Join(root, "sys", "block", "sde", "device"))
	if r := env.RunPCBAItem(context.Background(), "usb"); !r.Pass || !strings.Contains(r.Msg, "2/2") {
		t.Fatalf("2 distinct physical USB2 ports expected PASS, got: %+v", r)
	}

	// USB3 在 jms578_uas 模式下必须排除 sdd (JMS578 SATA 桥)，无额外 USB3 盘时必须 FAIL
	if r := env.RunPCBAItem(context.Background(), "usb3"); r.Pass {
		t.Fatalf("usb3 must exclude JMS578 SATA bridge disk: %+v", r)
	}
	// 接入独立 USB3 U 盘 sdf (2-2) -> PASS
	_ = os.MkdirAll(filepath.Join(root, "sys", "block", "sdf"), 0o755)
	_ = os.Symlink(usb3Flash, filepath.Join(root, "sys", "block", "sdf", "device"))
	if r := env.RunPCBAItem(context.Background(), "usb3"); !r.Pass || !strings.Contains(r.Msg, "sdf") {
		t.Fatalf("usb3 with real USB3 flash drive expected PASS, got: %+v", r)
	}

	// P2-2：3 核 NPU 改为单次调用 --cores 3 启用跨核哈希互校
	if r := env.RunPCBAItem(context.Background(), "npu"); !r.Pass || len(npuArgs) != 1 {
		t.Fatalf("3-core NPU expected 1 call with --cores 3, got r=%+v calls=%v", r, npuArgs)
	}
	if strings.Join(npuArgs[0], " ") != filepath.Join(root, "usr", "local", "lib", "factory-ctl", "model.rknn")+" --loops 10 --cores 3" {
		t.Fatalf("unexpected NPU args: %v", npuArgs[0])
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

func TestPureGoNetworkRouteParsingSecondaryExclusionPingAndPluginEnv(t *testing.T) {
	// P0-2：/proc/net/route 最小 metric 默认网关解析（按宿主端序构造十六进制网关，跨端序一致）
	encodeGW := func(a, b, c, d byte) string {
		v := binary.NativeEndian.Uint32([]byte{a, b, c, d})
		return strings.ToUpper(strconv.FormatUint(uint64(v), 16))
	}
	gw10 := encodeGW(10, 0, 0, 1)
	gw192 := encodeGW(192, 168, 1, 254)
	routeTable := strings.Join([]string{
		"Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT",
		"eth0\t00000000\t" + gw192 + "\t0003\t0\t0\t500\t00000000\t0\t0\t0",
		"eth0\t00000000\t" + gw10 + "\t0003\t0\t0\t100\t00000000\t0\t0\t0",
		"eth0\t0000A8C0\t00000000\t0001\t0\t0\t50\t00FFFFFF\t0\t0\t0",
		"eth1\t00000000\t" + gw192 + "\t0001\t0\t0\t10\t00000000\t0\t0\t0", // 缺少 RTF_GATEWAY(0x2)
	}, "\n")
	if got := DefaultGatewayForIface(routeTable, "eth0"); got != "10.0.0.1" {
		t.Fatalf("DefaultGatewayForIface(eth0) = %q, want 10.0.0.1", got)
	}
	if got := DefaultGatewayForIface(routeTable, "eth1"); got != "" {
		t.Fatalf("DefaultGatewayForIface(eth1 without RTF_GATEWAY) = %q, want empty", got)
	}

	// IsUsableGlobalIPv4 过滤 loopback / 169.254.0.0/16 / 0.0.0.0 / IPv6
	for _, tc := range []struct {
		ip   string
		want bool
	}{
		{"127.0.0.1", false},
		{"169.254.10.20", false},
		{"0.0.0.0", false},
		{"224.0.0.1", false},
		{"::1", false},
		{"10.0.0.90", true},
		{"192.168.100.5", true},
	} {
		if got := IsUsableGlobalIPv4(net.ParseIP(tc.ip)); got != tc.want {
			t.Fatalf("IsUsableGlobalIPv4(%s) = %v, want %v", tc.ip, got, tc.want)
		}
	}

	// P1-9：findSecondaryNIC 必须排除主口 EthPrimary.Iface；runPlugin 透传 HDMI_REQUIRED；P2-5：ping 拦截 0 packets transmitted
	root := t.TempDir()
	drvDir := filepath.Join(root, "sys", "bus", "usb", "drivers", "r8152")
	_ = os.MkdirAll(drvDir, 0o755)
	for _, nic := range []string{"end0", "eth1"} {
		_ = os.MkdirAll(filepath.Join(root, "sys", "class", "net", nic, "device"), 0o755)
		_ = os.Symlink(drvDir, filepath.Join(root, "sys", "class", "net", nic, "device", "driver"))
		_ = os.WriteFile(filepath.Join(root, "sys", "class", "net", nic, "carrier"), []byte("1\n"), 0o644)
		_ = os.WriteFile(filepath.Join(root, "sys", "class", "net", nic, "speed"), []byte("1000\n"), 0o644)
		_ = os.WriteFile(filepath.Join(root, "sys", "class", "net", nic, "duplex"), []byte("full\n"), 0o644)
	}
	_ = os.MkdirAll(filepath.Join(root, "proc", "net"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "proc", "net", "route"), []byte(strings.ReplaceAll(routeTable, "eth0", "end0")), 0o644)

	pluginDir := filepath.Join(root, "plugins")
	_ = os.MkdirAll(pluginDir, 0o755)
	_ = os.WriteFile(filepath.Join(pluginDir, "hdmi"), []byte("#!/bin/sh\necho ok\n"), 0o755)

	var gotEnv []string
	pingOut := "0 packets transmitted, 0 received, 0% packet loss"
	env := &Env{
		Spec: Spec{
			EthPrimary:   EthSpec{Iface: "end0", MinSpeedMbps: 1000, PingCount: 5, PingTries: 1, DHCPWaitSec: 1},
			EthSecondary: &EthSecondarySpec{Drivers: []string{"r8152"}},
			HDMIRequired: false,
		},
		RootDir:          root,
		PluginDir:        pluginDir,
		Sleep:            func(context.Context, time.Duration) error { return nil },
		InterfaceHasIPv4: func(string) bool { return true },
		Runner: stubRunner{
			fn: func(_ context.Context, name string, _ ...string) (string, string, error) {
				if name == "ping" {
					return pingOut, "", nil
				}
				return "", "", nil
			},
			envFn: func(_ context.Context, extraEnv []string, _ string, _ ...string) (string, string, error) {
				gotEnv = append([]string(nil), extraEnv...)
				return "no monitor (not required)", "", nil
			},
		},
	}

	if sec := env.findSecondaryNIC([]string{"r8152"}); sec != "eth1" {
		t.Fatalf("findSecondaryNIC must skip primary end0 and return eth1, got %q", sec)
	}
	// P2-5：ping 输出 "0 packets transmitted" 时即使带 "0% packet loss" 也必须 FAIL
	if r := env.RunPCBAItem(context.Background(), "eth"); r.Pass {
		t.Fatalf("eth ping with 0 packets transmitted must FAIL: %+v", r)
	}
	// 正常 ping 成功
	pingOut = "5 packets transmitted, 5 received, 0% packet loss"
	if r := env.RunPCBAItem(context.Background(), "eth"); !r.Pass || !strings.Contains(r.Msg, "10.0.0.1") {
		t.Fatalf("eth ping with pure-Go route gateway expected PASS, got: %+v", r)
	}

	// P1-9：hdmi 插件透传 HDMI_REQUIRED=0 / HDMI_REQUIRED=1
	if r := env.RunPCBAItem(context.Background(), "hdmi"); !r.Pass {
		t.Fatalf("hdmi plugin failed: %+v", r)
	}
	if len(gotEnv) != 1 || gotEnv[0] != "HDMI_REQUIRED=0" {
		t.Fatalf("expected HDMI_REQUIRED=0, got %v", gotEnv)
	}
	env.Spec.HDMIRequired = true
	_ = env.RunPCBAItem(context.Background(), "hdmi")
	if len(gotEnv) != 1 || gotEnv[0] != "HDMI_REQUIRED=1" {
		t.Fatalf("expected HDMI_REQUIRED=1, got %v", gotEnv)
	}
}

func TestDirectReadShortEOFTimeoutAndPgidGrandchildCleanup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("unix-specific direct read and pgid test")
	}
	dir := t.TempDir()

	// 1. P1-4：提前 EOF 短读必须明确报错
	shortFile := filepath.Join(dir, "short.bin")
	_ = os.WriteFile(shortFile, make([]byte, 4096), 0o600)
	if _, _, err := directReadBytes(context.Background(), shortFile, 1, false); err == nil || !strings.Contains(err.Error(), "short read") {
		t.Fatalf("expected short read error, got: %v", err)
	}

	// 2. P1-4：阻塞读在 ctx 超时时立即返回（用命名 FIFO 模拟无写入阻塞，验证不卡死）
	fifoPath := filepath.Join(dir, "block.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	// 打开只写端避免 open(O_RDONLY) 阻塞，保持无数据写入使 Read 阻塞
	wfd, err := os.OpenFile(fifoPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wfd.Close() }()
	toCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	_, _, rerr := directReadBytes(toCtx, fifoPath, 1, false)
	if rerr == nil {
		t.Fatal("expected timeout error on blocked FIFO read")
	}
	if time.Since(t0) > 2*time.Second {
		t.Fatalf("blocked directReadBytes did not abort promptly on ctx cancel: %v", time.Since(t0))
	}

	// 3. P1-8：runCmdWithPgid 取消后连同后台孙进程一并杀净
	pidFile := filepath.Join(dir, "grandchild.pid")
	cmdCtx, cmdCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cmdCancel()
	_, _, _ = runCmdWithPgid(cmdCtx, "/bin/sh", "-c", "sleep 60 & echo $! > "+pidFile+"; wait")
	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("grandchild pid file not written: %v", err)
	}
	gcPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || gcPID <= 1 {
		t.Fatalf("invalid grandchild pid: %q", string(rawPID))
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(gcPID, 0); err != nil {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	_ = syscall.Kill(gcPID, syscall.SIGKILL)
	t.Fatalf("grandchild pid %d survived process-group teardown", gcPID)
}
