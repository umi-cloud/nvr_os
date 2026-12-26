package factoryctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"factory-pc/internal/board"
	"factory-pc/internal/factoryctl/items"
)

// Controller 封装单轨统一 Go 产测核心的全部状态机与硬件操作，可被 CLI 与 factory-agent 进程内直接复用。
type Controller struct {
	Paths  Paths
	Cfg    *BoardConfig
	Vendor VendorStore
	Runner CmdRunner
	LED    LEDController

	// 以下为可注入边界，生产态自动使用真实内核/系统实现，单元测试可零副作用替换
	IsMountedFn         func(path string) bool
	ReadBootIDFn        func() string
	NowFn               func() time.Time
	SleepFn             func(ctx context.Context, d time.Duration) error
	VendorWaitMax       time.Duration
	VendorPollInterval  time.Duration
	AgingPollInterval   time.Duration
	AgingKillGrace      time.Duration
	NvrEdgeBin          string
	BootctlBin          string
	USBETHMacBin        string
	PowerActionFn       func(action string) error
	ReadMaxTempFn       func() (int, error)
	HasGlobalIPv4Fn     func(ctx context.Context) bool
	ReadFileFn          func(path string) ([]byte, error)
	ItemEnvCustomizerFn func(env *items.Env)
}

// NewController 加载当前板型配置并初始化 Controller；配置加载失败时仍返回可运行 boot 降级逻辑的实例与错误。
func NewController(paths Paths) (*Controller, error) {
	c := &Controller{
		Paths:              paths,
		Runner:             OSRunner{},
		VendorWaitMax:      5 * time.Second,
		VendorPollInterval: 100 * time.Millisecond,
		AgingPollInterval:  10 * time.Second,
		AgingKillGrace:     5 * time.Second,
	}
	cfg, err := LoadBoardConfig(paths)
	if err != nil {
		// 即使配置缺失或板型不匹配，也用默认 vendor_storage 配置支撑 boot 读 stage==shipped 判定
		c.Vendor = NewRealVendorStore(VendorStorageConfig{}, c.Runner)
		return c, err
	}
	c.Cfg = cfg
	c.Vendor = NewRealVendorStore(cfg.VendorStorage, c.Runner)
	c.LED = LEDController{SysfsDir: paths.InRoot(cfg.LED.SysfsDir)}
	return c, nil
}

func (c *Controller) now() time.Time {
	if c.NowFn != nil {
		return c.NowFn()
	}
	return time.Now()
}

func (c *Controller) sleep(ctx context.Context, d time.Duration) error {
	if c.SleepFn != nil {
		return c.SleepFn(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Controller) runner() CmdRunner {
	if c.Runner != nil {
		return c.Runner
	}
	return OSRunner{}
}

func (c *Controller) isMounted(path string) bool {
	if c.IsMountedFn != nil {
		return c.IsMountedFn(path)
	}
	cleanTarget, err := filepath.EvalSymlinks(path)
	if err != nil {
		cleanTarget = filepath.Clean(path)
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 5 && filepath.Clean(fields[4]) == cleanTarget {
				return true
			}
		}
		return false
	}
	data, err = os.ReadFile("/proc/mounts")
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && filepath.Clean(fields[1]) == cleanTarget {
			return true
		}
	}
	return false
}

// ReadBootID 返回本次启动唯一内核 boot_id（/proc/sys/kernel/random/boot_id）。
func (c *Controller) ReadBootID() string {
	if c.ReadBootIDFn != nil {
		return strings.TrimSpace(c.ReadBootIDFn())
	}
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", ""))
}

func (c *Controller) inFactory() bool {
	_, err := os.Stat(c.Paths.ActiveFile())
	return err == nil
}

func (c *Controller) setLED(state string, force bool) {
	if !force && !c.inFactory() {
		return
	}
	_ = c.LED.Set(state)
}

func (c *Controller) itemEnv() *items.Env {
	var spec items.Spec
	if c.Cfg != nil {
		spec = items.Spec{
			Board:                  c.Cfg.Board,
			OSFamily:               c.Cfg.OSFamily,
			HasVCache:              c.Cfg.Capabilities.HasVCache,
			HasRTCBattery:          c.Cfg.Capabilities.HasRTCBattery,
			RequireCert:            c.Cfg.Capabilities.RequireCert,
			RequireTEE:             c.Cfg.Capabilities.RequireTEE,
			DDRMinMB:               c.Cfg.Hardware.DDRMinMB,
			DDRTestMB:              c.Cfg.Hardware.DDRTestMB,
			DDRTestLoops:           c.Cfg.Hardware.DDRTestLoops,
			EMMCMinGB:              c.Cfg.Hardware.EMMCMinGB,
			EMMCRWTestMB:           c.Cfg.Hardware.EMMCRWTestMB,
			ThermalMaxC:            c.Cfg.Hardware.ThermalMaxC,
			PMICCompatiblePatterns: c.Cfg.Hardware.PMICCompatiblePatterns,
			EthPrimary: items.EthSpec{
				Iface:        c.Cfg.Hardware.EthPrimary.Iface,
				MinSpeedMbps: c.Cfg.Hardware.EthPrimary.MinSpeedMbps,
				PingTarget:   c.Cfg.Hardware.EthPrimary.PingTarget,
				PingCount:    c.Cfg.Hardware.EthPrimary.PingCount,
				PingTries:    c.Cfg.Hardware.EthPrimary.PingTries,
				DHCPWaitSec:  c.Cfg.Hardware.EthPrimary.DHCPWaitSec,
			},
			HDMIRequired: c.Cfg.Hardware.HDMIRequired,
		}
		if c.Cfg.Hardware.EthSecondary != nil {
			spec.EthSecondary = &items.EthSecondarySpec{
				Drivers:      c.Cfg.Hardware.EthSecondary.Drivers,
				MinSpeedMbps: c.Cfg.Hardware.EthSecondary.MinSpeedMbps,
				PingTarget:   c.Cfg.Hardware.EthSecondary.PingTarget,
				PingCount:    c.Cfg.Hardware.EthSecondary.PingCount,
				PingTries:    c.Cfg.Hardware.EthSecondary.PingTries,
				DHCPWaitSec:  c.Cfg.Hardware.EthSecondary.DHCPWaitSec,
			}
		}
		if c.Cfg.Hardware.SATA != nil {
			spec.SATA = &items.SATASpec{Mode: c.Cfg.Hardware.SATA.Mode, MinReadMbps: c.Cfg.Hardware.SATA.MinReadMbps}
		}
		if c.Cfg.Hardware.USB2 != nil {
			spec.USB2 = &items.USBSpec{MinPorts: c.Cfg.Hardware.USB2.MinPorts, MinReadMbps: c.Cfg.Hardware.USB2.MinReadMbps}
		}
		if c.Cfg.Hardware.USB3 != nil {
			spec.USB3 = &items.USBSpec{MinPorts: c.Cfg.Hardware.USB3.MinPorts, MinReadMbps: c.Cfg.Hardware.USB3.MinReadMbps}
		}
		if c.Cfg.Hardware.TF != nil {
			spec.TF = &items.TFSpec{Required: c.Cfg.Hardware.TF.Required, MinReadMbps: c.Cfg.Hardware.TF.MinReadMbps}
		}
		if c.Cfg.Hardware.RTC != nil {
			spec.RTC = &items.RTCSpec{
				Dev:         c.Cfg.Hardware.RTC.Dev,
				Drivers:     c.Cfg.Hardware.RTC.Drivers,
				MinEpoch:    c.Cfg.Hardware.RTC.MinEpoch,
				TickWaitSec: c.Cfg.Hardware.RTC.TickWaitSec,
			}
		}
		if c.Cfg.Hardware.NPU != nil {
			spec.NPU = &items.NPUSpec{
				Bin:       c.Cfg.Hardware.NPU.Bin,
				Model:     c.Cfg.Hardware.NPU.Model,
				CoreCount: c.Cfg.Hardware.NPU.CoreCount,
				Loops:     c.Cfg.Hardware.NPU.Loops,
			}
		}
		if c.Cfg.Hardware.Watchdog != nil {
			spec.Watchdog = &items.WatchdogSpec{
				SysfsState:   c.Cfg.Hardware.Watchdog.SysfsState,
				ExpectActive: c.Cfg.Hardware.Watchdog.ExpectActive,
			}
		}
		if c.Cfg.Hardware.IPCQC != nil {
			spec.IPCQC = toItemsIPCQC(*c.Cfg.Hardware.IPCQC)
		}
	}
	env := &items.Env{
		Spec:        spec,
		BoardFile:   c.Paths.BoardFile,
		RunDir:      c.Paths.RunDir,
		UserdataDir: c.Paths.UserdataDir,
		VCacheDir:   c.Paths.VCacheDir,
		PluginDir:   c.Paths.PluginDir,
		RootDir:     c.Paths.RootDir,
		Runner:      c.runner(),
		ReadFile:    c.ReadFileFn,
		IsMounted:   c.isMounted,
		Sleep:       c.sleep,
		Now:         c.now,
		CertVerify: func(ctx context.Context, sn string) error {
			_, err := c.CertVerify(ctx, sn)
			return err
		},
		LEDCheck: func() error {
			dir := strings.TrimSpace(c.LED.SysfsDir)
			if dir == "" {
				return fmt.Errorf("led sysfs_dir not configured")
			}
			info, err := os.Stat(dir)
			if err != nil || !info.IsDir() {
				return fmt.Errorf("led sysfs dir missing: %s", dir)
			}
			return c.LED.Set("busy")
		},
	}
	if c.ItemEnvCustomizerFn != nil {
		c.ItemEnvCustomizerFn(env)
	}
	return env
}

func toItemsIPCQC(q IPCQCConfig) *items.IPCQCSpec {
	return &items.IPCQCSpec{
		Bin:            q.Bin,
		TimeoutSec:     q.TimeoutSec,
		HasDisplay:     q.HasDisplay,
		RotateDeg:      q.RotateDeg,
		HasSensor:      q.HasSensor,
		SensorDriver:   q.SensorDriver,
		SensorWidth:    q.SensorWidth,
		SensorHeight:   q.SensorHeight,
		SensorFormat:   q.SensorFormat,
		HasTF:          q.HasTF,
		TFRequired:     q.TFRequired,
		HasAudio:       q.HasAudio,
		AudioRMSMin:    q.AudioRMSMin,
		HasMotor:       q.HasMotor,
		MotorPanGPIOs:  q.MotorPanGPIOs,
		MotorTiltGPIOs: q.MotorTiltGPIOs,
		HasIRCut:       q.HasIRCut,
		IRCutGPIOs:     q.IRCutGPIOs,
		HasLEDs:        q.HasLEDs,
		LEDNames:       q.LEDNames,
		KeyMode:        q.KeyMode,
	}
}

func (c *Controller) maxTempC() (int, error) {
	if c.ReadMaxTempFn != nil {
		return c.ReadMaxTempFn()
	}
	return c.itemEnv().MaxTempC()
}

func (c *Controller) hasGlobalIPv4(ctx context.Context) bool {
	if c.HasGlobalIPv4Fn != nil {
		return c.HasGlobalIPv4Fn(ctx)
	}
	return items.HasAnyGlobalIPv4()
}

func (c *Controller) execPowerAction(action string) error {
	if c.PowerActionFn != nil {
		return c.PowerActionFn(action)
	}
	return ExecSystemPowerAction(action)
}

// ExecSystemPowerAction 检测 /run/systemd/system 存在则优先调 systemctl 并失败回退 /sbin/<action>，
// 非 systemd 环境直接调 /sbin/<action>。
func ExecSystemPowerAction(action string) error {
	if action == "" || action == "none" {
		return nil
	}
	if action != "poweroff" && action != "reboot" {
		return fmt.Errorf("unsupported power action: %q", action)
	}
	runCmd := func(name string, args ...string) error {
		out, err := exec.Command(name, args...).CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s %v failed: %w (%s)", name, args, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	if st, err := os.Stat("/run/systemd/system"); err == nil && st.IsDir() {
		if sc, lerr := exec.LookPath("systemctl"); lerr == nil && strings.TrimSpace(sc) != "" {
			if err := runCmd(sc, action); err == nil {
				return nil
			}
		}
	}
	fallback := "/sbin/" + action
	if _, err := os.Stat(fallback); err != nil {
		if lp, lerr := exec.LookPath(action); lerr == nil && strings.TrimSpace(lp) != "" {
			fallback = lp
		}
	}
	return runCmd(fallback)
}

// Profile 返回当前板型档案（直接由 /etc/nvr/factory-board.yaml 生成，无板型名猜测）。
func (c *Controller) Profile() board.Profile {
	if c.Cfg == nil {
		return board.Profile{}
	}
	return board.ProfileFromCapabilities(
		c.Cfg.Board,
		c.Cfg.OSFamily,
		c.Cfg.Capabilities.MACCount,
		c.Cfg.Capabilities.SNPrefix,
	)
}

type summaryDoc struct {
	Board  string   `json:"board"`
	Stage  string   `json:"stage"`
	SN     string   `json:"sn"`
	Result string   `json:"result"`
	Full   bool     `json:"full"`
	Failed []string `json:"failed"`
	Time   string   `json:"time"`
}

func (c *Controller) writeSummary(stage, sn, result string, full bool, failed []string) error {
	if failed == nil {
		failed = []string{}
	}
	bName := ""
	if c.Cfg != nil {
		bName = c.Cfg.Board
	}
	doc := summaryDoc{
		Board:  bName,
		Stage:  stage,
		SN:     sn,
		Result: result,
		Full:   full,
		Failed: failed,
		Time:   c.now().UTC().Format(time.RFC3339),
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	return AtomicWriteFile(c.Paths.SummaryFile(), append(raw, '\n'), 0o644)
}

// ReadResultRaw 读取 results.jsonl 与 summary.json 拼装结果。
func (c *Controller) ReadResultRaw() string {
	var b strings.Builder
	if r, err := os.ReadFile(c.Paths.ResultsFile()); err == nil && len(r) > 0 {
		b.Write(r)
		if r[len(r)-1] != '\n' {
			b.WriteByte('\n')
		}
	}
	if s, err := os.ReadFile(c.Paths.SummaryFile()); err == nil && len(s) > 0 {
		b.Write(s)
		if s[len(s)-1] != '\n' {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// ReadSummary 解析 /run/factory-ctl/results.jsonl 与 summary.json。
func (c *Controller) ReadSummary() board.TestSummary {
	return board.ParseResult(c.ReadResultRaw())
}

// RunTests 按顺序执行指定测项（为空时执行 cfg.PCBAItems 全部测项），持 test.lock。
func (c *Controller) RunTests(ctx context.Context, requested []string) (board.TestSummary, error) {
	if c.Cfg == nil {
		return board.TestSummary{}, &ExitError{Code: ExitUsage, Msg: "board config not loaded"}
	}
	list := requested
	if len(list) == 0 {
		list = append([]string(nil), c.Cfg.PCBAItems...)
	}
	if len(list) == 0 {
		return board.TestSummary{}, &ExitError{Code: ExitUsage, Msg: "no test items configured for board " + c.Cfg.Board}
	}

	lock, err := AcquireLock(c.Paths.TestLockFile())
	if err != nil {
		return board.TestSummary{}, err
	}
	defer lock.Release()

	full := len(requested) == 0 && len(c.Cfg.SkipItems) == 0 && !c.Cfg.HasOverride
	info, _ := c.Vendor.ReadInfo(ctx)

	_ = os.MkdirAll(c.Paths.RunDir, 0o755)
	_ = os.WriteFile(c.Paths.ResultsFile(), nil, 0o644)
	_ = os.WriteFile(c.Paths.ScreenFile(), nil, 0o644)
	if err := c.writeSummary(info.Stage, info.SN, "RUNNING", full, nil); err != nil {
		return board.TestSummary{}, err
	}
	c.setLED("busy", false)

	env := c.itemEnv()
	var results []board.ItemResult
	var failed []string
	var resultsBuf strings.Builder
	var screenBuf strings.Builder

	for _, name := range list {
		if ctx.Err() != nil {
			return board.TestSummary{}, &ExitError{Code: ExitSigTerm, Err: ctx.Err()}
		}
		if c.Cfg.IsSkipped(name) {
			it := board.ItemResult{Item: name, Pass: true, Skip: true, Msg: "skipped by skip_items", Sec: 0}
			results = append(results, it)
			line, _ := json.Marshal(it)
			resultsBuf.Write(line)
			resultsBuf.WriteByte('\n')
			fmt.Fprintf(&screenBuf, "%s|SKIP|0s|%s\n", name, strings.ReplaceAll(it.Msg, "|", " "))
			continue
		}

		to := 120 * time.Second
		if name == "ddr" {
			to = 900 * time.Second
		}
		itemCtx, cancel := context.WithTimeout(ctx, to)
		t0 := time.Now()
		res := env.RunPCBAItem(itemCtx, name)
		sec := int(time.Since(t0).Seconds())
		timedOut := errors.Is(itemCtx.Err(), context.DeadlineExceeded)
		cancel()

		if timedOut {
			res = items.Result{Pass: false, Msg: fmt.Sprintf("timeout after %ds", int(to.Seconds()))}
		}
		// 非 skip_items 测项（如可选硬件未装）绝不以 skip=true 写入 results.jsonl，避免误判 FullPass=false
		it := board.ItemResult{
			Item: name,
			Pass: res.Pass,
			Skip: false,
			Msg:  res.Msg,
			Sec:  sec,
		}
		results = append(results, it)
		line, _ := json.Marshal(it)
		resultsBuf.Write(line)
		resultsBuf.WriteByte('\n')

		stLabel := "OK"
		if it.Skip {
			stLabel = "SKIP"
		} else if !it.Pass {
			stLabel = "FAIL"
			failed = append(failed, name)
		}
		fmt.Fprintf(&screenBuf, "%s|%s|%ds|%s\n", name, stLabel, sec, strings.ReplaceAll(it.Msg, "|", " "))
		_ = AtomicWriteFile(c.Paths.ResultsFile(), []byte(resultsBuf.String()), 0o644)
		_ = AtomicWriteFile(c.Paths.ScreenFile(), []byte(screenBuf.String()), 0o644)
	}

	overall := "PASS"
	if len(failed) > 0 {
		overall = "FAIL"
		c.setLED("fail", false)
	} else {
		c.setLED("pass", false)
	}
	if err := c.writeSummary(info.Stage, info.SN, overall, full, failed); err != nil {
		return board.TestSummary{}, err
	}
	summary := board.TestSummary{
		Board:    c.Cfg.Board,
		Stage:    info.Stage,
		SN:       info.SN,
		Status:   overall,
		FullPass: overall == "PASS" && full,
		Failed:   failed,
		Time:     c.now().UTC().Format(time.RFC3339),
		Items:    results,
	}
	for _, it := range results {
		if it.Skip {
			summary.SkippedAny = true
			summary.FullPass = false
		}
	}
	if len(failed) > 0 {
		return summary, &ExitError{Code: ExitFail, Msg: fmt.Sprintf("test failed: %s", strings.Join(failed, ", "))}
	}
	return summary, nil
}
