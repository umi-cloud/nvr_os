package factoryctl

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// BootResult 记录开机分流决策结果。
type BootResult struct {
	Stage        string
	SN           string
	Mode         string // normal | pcba | aging | finish | novendor | unknown
	Active       bool
	AgentEnabled bool
	Warning      string
}

// Boot 执行规格书 5.1 节统一开机分流决策：
// 1) 早于网络/校时采样 rtc0 -> /run/factory-ctl/rtc-boot-epoch
// 2) 等 /dev/vendor_storage (<=5s) 读取 stage + sn
// 3) stage == shipped (或空 stage + 非空 SN 老板) -> 静默清扫残余 /userdata/.factory-ctl-* 后 <50ms 退出且不写 active/agent-enabled
// 4) vendor_storage 超时 -> 若 /userdata/nvr/certs/ 已有合法设备证书则告警放行正常业务，否则 active + mode=novendor + 红灯且不写 agent-enabled
// 5) 配置缺失或板型不匹配 -> active + mode=unknown + 红灯且不写 agent-enabled
// 6) 产测阶段（空/pcba/pcba-pass/aging-pass）-> 写 active + agent-enabled + mode
func (c *Controller) Boot(ctx context.Context, cfgErr error) (BootResult, error) {
	if err := os.MkdirAll(c.Paths.RunDir, 0o755); err != nil {
		return BootResult{}, fmt.Errorf("mkdir %s: %w", c.Paths.RunDir, err)
	}
	_ = os.Remove(c.Paths.ActiveFile())
	_ = os.Remove(c.Paths.AgentEnabledFile())

	// 1. 采样硬件 RTC 启动时间戳快照（早于网络与校时，供 qc rtc 拦截死电池）
	c.sampleRTCBootEpoch()

	// 2. 等待 /dev/vendor_storage 就绪（<=5s）
	vendorReady := c.waitVendorReady(ctx)
	if !vendorReady {
		return c.handleVendorUnavailable("vendor_storage timed out")
	}

	stage, stErr := c.Vendor.ReadStage(ctx)
	sn, snErr := c.Vendor.ReadSN(ctx)
	if stErr != nil || snErr != nil {
		return c.handleVendorUnavailable(fmt.Sprintf("vendor_storage read error (stage=%v sn=%v)", stErr, snErr))
	}
	stage = strings.TrimSpace(stage)
	sn = strings.TrimSpace(sn)

	// 3. 已出货态（或空 stage + 非空 SN 老开发板）：极速静默清扫残余证据后放行正常业务
	if stage == "shipped" || (stage == "" && sn != "") {
		c.sweepFactoryResidualsSilent()
		_ = AtomicWriteFile(c.Paths.ModeFile(), []byte("normal\n"), 0o644)
		if c.Cfg != nil && c.Cfg.OSFamily == "nvr-os" && strings.TrimSpace(c.LED.SysfsDir) != "" {
			_ = c.LED.Set("aging") // 正常出货开机早期切 heartbeat 待 led-watch 接管
		}
		return BootResult{Stage: stage, SN: sn, Mode: "normal", Active: false, AgentEnabled: false}, nil
	}

	// 4. 非 shipped 态但板级配置缺失/板型不匹配 -> unknown 红灯阻断，且不写 agent-enabled
	if cfgErr != nil || c.Cfg == nil {
		_ = AtomicWriteFile(c.Paths.ModeFile(), []byte("unknown\n"), 0o644)
		_ = AtomicWriteFile(c.Paths.ActiveFile(), []byte("1\n"), 0o644)
		c.setFaultLED()
		return BootResult{
			Stage:        stage,
			SN:           sn,
			Mode:         "unknown",
			Active:       true,
			AgentEnabled: false,
			Warning:      fmt.Sprintf("board config invalid: %v", cfgErr),
		}, nil
	}

	// 5. 阶段映射
	var mode string
	switch stage {
	case "", "pcba":
		mode = "pcba"
	case "pcba-pass":
		mode = "aging"
	case "aging-pass":
		mode = "finish"
	default:
		_ = AtomicWriteFile(c.Paths.ModeFile(), []byte("unknown\n"), 0o644)
		_ = AtomicWriteFile(c.Paths.ActiveFile(), []byte("1\n"), 0o644)
		c.setLED("fail", true)
		return BootResult{Stage: stage, SN: sn, Mode: "unknown", Active: true, AgentEnabled: false}, nil
	}

	// 6. 合法产测态：同时写 active、agent-enabled 与 mode
	if err := AtomicWriteFile(c.Paths.ModeFile(), []byte(mode+"\n"), 0o644); err != nil {
		return BootResult{}, err
	}
	if err := AtomicWriteFile(c.Paths.ActiveFile(), []byte("1\n"), 0o644); err != nil {
		return BootResult{}, err
	}
	if err := AtomicWriteFile(c.Paths.AgentEnabledFile(), []byte("1\n"), 0o644); err != nil {
		return BootResult{}, err
	}

	if !c.isMounted(c.Paths.UserdataDir) || (c.Cfg.Capabilities.HasVCache && !c.isMounted(c.Paths.VCacheDir)) {
		c.setLED("fail", true)
	} else {
		c.setLED("busy", true)
	}
	return BootResult{Stage: stage, SN: sn, Mode: mode, Active: true, AgentEnabled: true}, nil
}

func (c *Controller) handleVendorUnavailable(reason string) (BootResult, error) {
	if HasValidDeviceCert(c.Paths.CertsDir()) {
		warn := reason + ", but valid device certificate exists under " + c.Paths.CertsDir() + "; allowing normal boot"
		log.Printf("factory-ctl boot WARN: %s", warn)
		_ = AtomicWriteFile(c.Paths.ModeFile(), []byte("normal\n"), 0o644)
		return BootResult{Mode: "normal", Warning: warn}, nil
	}
	_ = AtomicWriteFile(c.Paths.ModeFile(), []byte("novendor\n"), 0o644)
	_ = AtomicWriteFile(c.Paths.ActiveFile(), []byte("1\n"), 0o644)
	// 严禁写 agent-enabled，消除 novendor 死循环重启
	c.setFaultLED()
	return BootResult{Mode: "novendor", Active: true, AgentEnabled: false, Warning: reason}, nil
}

// setFaultLED 在进入 novendor/unknown 故障态时点亮故障灯；若配置缺失导致 SysfsDir 为空，自动探测常见默认 LED。
func (c *Controller) setFaultLED() {
	if strings.TrimSpace(c.LED.SysfsDir) != "" {
		c.setLED("fail", true)
		return
	}
	for _, cand := range []string{"/sys/class/leds/red", "/sys/class/leds/work-led", "/sys/class/leds/blue"} {
		dir := c.Paths.InRoot(cand)
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			_ = (LEDController{SysfsDir: dir}).Set("fail")
			return
		}
	}
}

func (c *Controller) sampleRTCBootEpoch() {
	dst := c.Paths.RTCBootEpochFile()
	if info, err := os.Stat(dst); err == nil && info.Size() > 0 {
		return
	}
	rtcDev := "rtc0"
	if c.Cfg != nil && c.Cfg.Hardware.RTC != nil && strings.TrimSpace(c.Cfg.Hardware.RTC.Dev) != "" {
		rtcDev = strings.TrimSpace(c.Cfg.Hardware.RTC.Dev)
	}
	epochPath := c.Paths.InRoot(filepath.Join("/sys/class/rtc", rtcDev, "since_epoch"))
	raw, err := os.ReadFile(epochPath)
	if err != nil {
		return
	}
	s := strings.TrimSpace(string(raw))
	if _, perr := strconv.ParseInt(s, 10, 64); perr != nil {
		return
	}
	_ = AtomicWriteFile(dst, []byte(s+"\n"), 0o644)
}

func (c *Controller) waitVendorReady(ctx context.Context) bool {
	if c.Vendor == nil {
		return false
	}
	if c.Vendor.Ready() {
		return true
	}
	maxWait := c.VendorWaitMax
	if maxWait <= 0 {
		maxWait = 5 * time.Second
	}
	interval := c.VendorPollInterval
	if interval <= 0 {
		interval = 100 * time.Millisecond
	}
	deadline := time.Now().Add(maxWait)
	for time.Now().Before(deadline) {
		if err := c.sleep(ctx, interval); err != nil {
			return c.Vendor.Ready()
		}
		if c.Vendor.Ready() {
			return true
		}
	}
	return c.Vendor.Ready()
}

// sweepFactoryResidualsSilent 在 stage==shipped 开机时静默清扫可能因步骤 7-8 间掉电残存的产测文件。
func (c *Controller) sweepFactoryResidualsSilent() {
	patterns := []string{
		filepath.Join(c.Paths.UserdataDir, ".factory-ctl-*"),
		filepath.Join(c.Paths.VCacheDir, ".factory-ctl-*"),
	}
	for _, pat := range patterns {
		matches, _ := filepath.Glob(pat)
		for _, m := range matches {
			_ = os.RemoveAll(m)
		}
	}
}
