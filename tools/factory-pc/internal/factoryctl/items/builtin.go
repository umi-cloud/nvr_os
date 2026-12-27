package items

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const qcPollInterval = 500 * time.Millisecond

// StdinRunner 为支持标准输入管道的可选 Runner 扩展接口（供单测注入 nvr-tee-seal 等命令）。
type StdinRunner interface {
	RunWithStdin(ctx context.Context, stdin, name string, args ...string) (stdout, stderr string, err error)
}

// EnvRunner 为支持附加环境变量的可选 Runner 扩展接口（供单测验证插件环境变量透传）。
type EnvRunner interface {
	RunWithEnv(ctx context.Context, extraEnv []string, name string, args ...string) (stdout, stderr string, err error)
}

func (e *Env) runWithStdin(ctx context.Context, stdin, name string, args ...string) (string, string, error) {
	if sr, ok := e.runner().(StdinRunner); ok {
		return sr.RunWithStdin(ctx, stdin, name, args...)
	}
	return runCmdWithPgidAndStdin(ctx, stdin, name, args...)
}

func (e *Env) runWithEnv(ctx context.Context, extraEnv []string, name string, args ...string) (string, string, error) {
	if er, ok := e.runner().(EnvRunner); ok {
		return er.RunWithEnv(ctx, extraEnv, name, args...)
	}
	if e.Runner != nil {
		return e.Runner.Run(ctx, name, args...)
	}
	return runCmdWithPgidAndEnv(ctx, extraEnv, name, args...)
}

// RunPCBAItem 执行单个 PCBA 测项（支持 14 项内建、ipc:<mode> 与薄外部插件）。
func (e *Env) RunPCBAItem(ctx context.Context, name string) Result {
	switch name {
	case "board":
		return e.runBoard()
	case "ddr":
		return e.runDDR(ctx)
	case "emmc":
		return e.runEMMC(ctx)
	case "eth":
		return e.runEth(ctx, false)
	case "usbeth":
		return e.runUSBEth(ctx, false)
	case "sata":
		return e.runSATA(ctx, false)
	case "usb":
		return e.runUSB2(ctx, false)
	case "usb3":
		return e.runUSB3(ctx)
	case "tf":
		return e.runTF(ctx)
	case "rtc":
		return e.runRTC(ctx, false)
	case "thermal":
		return e.runThermal(ctx, false)
	case "tee":
		return e.runTEE(ctx)
	case "npu":
		return e.runNPU(ctx)
	case "watchdog":
		return e.runWatchdog()
	default:
		if strings.HasPrefix(name, "ipc:") {
			return e.runIPCModeItem(ctx, strings.TrimPrefix(name, "ipc:"))
		}
		return e.runPlugin(ctx, name)
	}
}

// pollQCReady 在当前单项上下文超时（item_timeout_sec）内持续轮询等待外设或链路就绪：
// 首次已就绪时立即返回（不人为拖慢），未就绪时每 500ms 重试直至通过或上下文到期。
func (e *Env) pollQCReady(ctx context.Context, fn func(context.Context) Result) Result {
	last := fn(ctx)
	if last.Pass || last.Skip {
		return last
	}
	for {
		if ctx.Err() != nil {
			return last
		}
		if err := e.sleep(ctx, qcPollInterval); err != nil {
			return last
		}
		if ctx.Err() != nil {
			return last
		}
		res := fn(ctx)
		if res.Pass || res.Skip {
			return res
		}
		if strings.TrimSpace(res.Msg) != "" {
			last = res
		}
	}
}

// RunQCItem 执行单个整机快检内建测项（builtin_items 模式）。
func (e *Env) RunQCItem(ctx context.Context, name, sn string) Result {
	switch name {
	case "sata":
		return e.pollQCReady(ctx, func(c context.Context) Result { return e.runSATA(c, true) })
	case "eth":
		return e.pollQCReady(ctx, func(c context.Context) Result { return e.runEth(c, true) })
	case "usbeth":
		return e.pollQCReady(ctx, func(c context.Context) Result { return e.runUSBEth(c, true) })
	case "usb":
		return e.pollQCReady(ctx, func(c context.Context) Result { return e.runUSB2(c, true) })
	case "rtc":
		return e.runRTC(ctx, true)
	case "thermal":
		return e.runThermal(ctx, true)
	case "cert":
		if !e.Spec.RequireCert {
			return Result{Pass: true, Skip: true, Msg: "require_cert=false"}
		}
		if e.CertVerify == nil {
			return Result{Pass: false, Msg: "cert verifier unavailable"}
		}
		if err := e.CertVerify(ctx, sn); err != nil {
			return Result{Pass: false, Msg: "cert-verify failed: " + err.Error()}
		}
		return Result{Pass: true, Msg: "cert & OP-TEE key verified"}
	case "led":
		if e.LEDCheck == nil {
			return Result{Pass: true, Skip: true, Msg: "led not configured"}
		}
		if err := e.LEDCheck(); err != nil {
			return Result{Pass: false, Msg: "led check failed: " + err.Error()}
		}
		return Result{Pass: true, Msg: "work-led writable ok"}
	default:
		return e.runPlugin(ctx, name)
	}
}

func (e *Env) runPlugin(ctx context.Context, name string) Result {
	if strings.Contains(name, "/") || strings.Contains(name, "..") || name == "" {
		return Result{Pass: false, Msg: fmt.Sprintf("invalid plugin name: %q", name)}
	}
	dir := strings.TrimSpace(e.PluginDir)
	if dir == "" {
		dir = "/usr/local/lib/factory-ctl/plugins"
	}
	pluginPath := filepath.Join(dir, name)
	info, err := os.Stat(pluginPath)
	if err != nil || info.IsDir() {
		return Result{Pass: false, Msg: fmt.Sprintf("unknown test item or missing plugin: %s", name)}
	}
	var extraEnv []string
	if name == "hdmi" {
		if e.Spec.HDMIRequired {
			extraEnv = append(extraEnv, "HDMI_REQUIRED=1")
		} else {
			extraEnv = append(extraEnv, "HDMI_REQUIRED=0")
		}
	}
	out, serr, err := e.runWithEnv(ctx, extraEnv, pluginPath)
	msg := nonEmptyOr(lastLine(out), strings.TrimSpace(serr))
	if err != nil {
		if msg == "" {
			msg = err.Error()
		}
		return Result{Pass: false, Msg: msg}
	}
	return Result{Pass: true, Msg: nonEmptyOr(msg, "ok")}
}

// BuildIPCQCArgs 按规格书 4.4 节从 hardware.ipc_qc 全量构造能力化 factory-qc 参数。
func BuildIPCQCArgs(spec IPCQCSpec, mode, sn, boardName, reportPath string) []string {
	b2i := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	intsCSV := func(nums []int) string {
		parts := make([]string, 0, len(nums))
		for _, n := range nums {
			parts = append(parts, strconv.Itoa(n))
		}
		return strings.Join(parts, ",")
	}

	args := []string{"--mode", mode}
	if mode == "sensor" {
		args = append(args, "--bare-sensor")
	}
	if spec.TimeoutSec > 0 {
		args = append(args, "--timeout", strconv.Itoa(spec.TimeoutSec))
	}
	if reportPath != "" {
		args = append(args, "--report", reportPath)
	}
	if sn != "" {
		args = append(args, "--sn", sn)
	}
	if boardName != "" {
		args = append(args, "--board", boardName)
	}
	args = append(args,
		"--has-display", b2i(spec.HasDisplay),
		"--has-sensor", b2i(spec.HasSensor),
		"--has-tf", b2i(spec.HasTF),
		"--tf-required", b2i(spec.TFRequired),
		"--has-audio", b2i(spec.HasAudio),
		"--has-motor", b2i(spec.HasMotor),
		"--has-ircut", b2i(spec.HasIRCut),
		"--has-leds", b2i(spec.HasLEDs),
	)
	if spec.HasDisplay {
		args = append(args, "--rotate", strconv.Itoa(spec.RotateDeg))
	}
	if spec.SensorDriver != "" {
		args = append(args, "--sensor-driver", spec.SensorDriver)
	}
	if spec.SensorWidth > 0 && spec.SensorHeight > 0 {
		args = append(args, "--sensor-size", fmt.Sprintf("%dx%d", spec.SensorWidth, spec.SensorHeight))
	}
	if spec.SensorFormat != "" {
		args = append(args, "--sensor-fmt", spec.SensorFormat)
	}
	if spec.AudioRMSMin > 0 {
		args = append(args, "--rms-min", strconv.Itoa(spec.AudioRMSMin))
	}
	if len(spec.MotorPanGPIOs) > 0 {
		args = append(args, "--pan-gpios", intsCSV(spec.MotorPanGPIOs))
	}
	if len(spec.MotorTiltGPIOs) > 0 {
		args = append(args, "--tilt-gpios", intsCSV(spec.MotorTiltGPIOs))
	}
	if len(spec.IRCutGPIOs) > 0 {
		args = append(args, "--ircut-gpios", intsCSV(spec.IRCutGPIOs))
	}
	if len(spec.LEDNames) > 0 {
		args = append(args, "--led-names", strings.Join(spec.LEDNames, ","))
	}
	if strings.TrimSpace(spec.KeyMode) != "" {
		args = append(args, "--key-mode", strings.TrimSpace(spec.KeyMode))
	}
	return args
}

func (e *Env) runIPCModeItem(ctx context.Context, mode string) Result {
	if e.Spec.IPCQC == nil || strings.TrimSpace(e.Spec.IPCQC.Bin) == "" {
		return Result{Pass: false, Msg: "hardware.ipc_qc.bin not configured for ipc:" + mode}
	}
	args := BuildIPCQCArgs(*e.Spec.IPCQC, mode, "", e.Spec.Board, "")
	out, serr, err := e.runner().Run(ctx, e.sysPath(e.Spec.IPCQC.Bin), args...)
	msg := nonEmptyOr(lastLine(out), strings.TrimSpace(serr))
	if err != nil {
		if msg == "" {
			msg = err.Error()
		}
		return Result{Pass: false, Msg: msg}
	}
	return Result{Pass: true, Msg: nonEmptyOr(msg, "ok")}
}
