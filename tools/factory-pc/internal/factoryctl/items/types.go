package items

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Result 表示单项硬件测试执行结果。
type Result struct {
	Pass bool
	Skip bool
	Msg  string
}

// Runner 抽象受限子命令执行（固定参数，进程组隔离）。
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error)
}

type osRunner struct{}

func (osRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	return runCmdWithPgid(ctx, name, args...)
}

// EthSpec 主网口测试参数。
type EthSpec struct {
	Iface        string
	MinSpeedMbps int
	PingTarget   string
	PingCount    int
	PingTries    int
	DHCPWaitSec  int
}

// EthSecondarySpec 副网口测试参数。
type EthSecondarySpec struct {
	Drivers      []string
	MinSpeedMbps int
	PingTarget   string
	PingCount    int
	PingTries    int
	DHCPWaitSec  int
}

// SATASpec SATA/存储桥测试参数。
type SATASpec struct {
	Mode        string // native_ahci | jms578_uas | nvme | none
	MinReadMbps int
}

// USBSpec USB 块设备测试参数。
type USBSpec struct {
	MinPorts    int
	MinReadMbps int
}

// TFSpec TF 卡槽测试参数。
type TFSpec struct {
	Required    bool
	MinReadMbps int
}

// RTCSpec 硬件时钟测试参数。
type RTCSpec struct {
	Dev         string
	Drivers     []string
	MinEpoch    int64
	TickWaitSec int
}

// NPUSpec NPU 自检测试参数。
type NPUSpec struct {
	Bin       string
	Model     string
	CoreCount int
	Loops     int
}

// WatchdogSpec 看门狗测试参数。
type WatchdogSpec struct {
	SysfsState   string
	ExpectActive bool
}

// IPCQCSpec IPC 能力化 C 插件参数。
type IPCQCSpec struct {
	Bin            string
	TimeoutSec     int
	HasDisplay     bool
	RotateDeg      int
	HasSensor      bool
	SensorDriver   string
	SensorWidth    int
	SensorHeight   int
	SensorFormat   string
	HasTF          bool
	TFRequired     bool
	HasAudio       bool
	AudioRMSMin    int
	HasMotor       bool
	MotorPanGPIOs  []int
	MotorTiltGPIOs []int
	HasIRCut       bool
	IRCutGPIOs     []int
	HasLEDs        bool
	LEDNames       []string
	KeyMode        string
}

// Spec 描述当前板型所有内建测项的声明式参数。
type Spec struct {
	Board                  string
	OSFamily               string
	HasVCache              bool
	HasRTCBattery          bool
	RequireCert            bool
	RequireTEE             bool
	DDRMinMB               int
	DDRTestMB              int
	DDRTestLoops           int
	EMMCMinGB              int
	EMMCRWTestMB           int
	ThermalMaxC            int
	PMICCompatiblePatterns []string
	EthPrimary             EthSpec
	EthSecondary           *EthSecondarySpec
	SATA                   *SATASpec
	USB2                   *USBSpec
	USB3                   *USBSpec
	TF                     *TFSpec
	RTC                    *RTCSpec
	NPU                    *NPUSpec
	Watchdog               *WatchdogSpec
	IPCQC                  *IPCQCSpec
	HDMIRequired           bool
}

// Env 聚合测项执行依赖，所有文件系统/系统调用边界均可注入供单测完整覆盖。
type Env struct {
	Spec Spec

	BoardFile   string
	RunDir      string
	UserdataDir string
	VCacheDir   string
	PluginDir   string
	RootDir     string // 仅测试时覆写（默认 "/"）

	Runner                      Runner
	ReadFile                    func(path string) ([]byte, error)
	WriteFile                   func(path string, data []byte, perm os.FileMode) error
	IsMounted                   func(path string) bool
	ReadBlockMB                 func(ctx context.Context, devPath string, mb int) (int, error)
	InterfaceHasIPv4            func(iface string) bool
	AllowBufferedDirectFallback bool // 仅单元测试在 tmpfs 目录运行时开启
	Sleep                       func(ctx context.Context, d time.Duration) error
	Now                         func() time.Time
	CertVerify                  func(ctx context.Context, sn string) error
	LEDCheck                    func() error
}

func (e *Env) runner() Runner {
	if e.Runner != nil {
		return e.Runner
	}
	return osRunner{}
}

func (e *Env) readFile(path string) ([]byte, error) {
	if e.ReadFile != nil {
		return e.ReadFile(path)
	}
	return os.ReadFile(path)
}

func (e *Env) readTrimmed(path string) (string, error) {
	b, err := e.readFile(path)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", "")), nil
}

func (e *Env) writeFile(path string, data []byte, perm os.FileMode) error {
	if e.WriteFile != nil {
		return e.WriteFile(path, data, perm)
	}
	return os.WriteFile(path, data, perm)
}

func (e *Env) sleep(ctx context.Context, d time.Duration) error {
	if e.Sleep != nil {
		return e.Sleep(ctx, d)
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

func (e *Env) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Env) sysPath(abs string) string {
	root := strings.TrimSpace(e.RootDir)
	if root == "" || root == "/" {
		return abs
	}
	cleaned := filepath.Clean(abs)
	if strings.HasPrefix(cleaned, root+string(filepath.Separator)) || cleaned == root {
		return cleaned
	}
	return filepath.Join(root, strings.TrimPrefix(cleaned, "/"))
}

func (e *Env) readBlockMB(ctx context.Context, devPath string, mb int) (int, error) {
	if e.ReadBlockMB != nil {
		return e.ReadBlockMB(ctx, devPath, mb)
	}
	speed, _, err := directReadBytes(ctx, devPath, mb, false)
	return speed, err
}

func (e *Env) isMounted(path string) bool {
	if e.IsMounted != nil {
		return e.IsMounted(path)
	}
	return defaultIsMounted(path)
}

func defaultIsMounted(target string) bool {
	cleanTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		cleanTarget = filepath.Clean(target)
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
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
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 5 && filepath.Clean(fields[4]) == cleanTarget {
			return true
		}
	}
	return false
}
