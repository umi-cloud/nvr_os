package factoryctl

import (
	"os"
	"path/filepath"
	"strings"
)

const (
	DefaultBoardConfigPath = "/etc/nvr/factory-board.yaml"
	DefaultBoardFilePath   = "/etc/nvr/board"
	DefaultRunDir          = "/run/factory-ctl"
	DefaultUserdataDir     = "/userdata"
	DefaultVCacheDir       = "/vcache"
	DefaultRootDir         = "/"
	DefaultPluginDir       = "/usr/local/lib/factory-ctl/plugins"
	DefaultRootCAPath      = "/etc/ssl/local/root-ca.pem"
)

// Paths 集中管理板端产测全部关键目录与文件路径，支持通过环境变量覆写供单元测试隔离运行。
type Paths struct {
	BoardConfig string
	BoardFile   string
	RunDir      string
	UserdataDir string
	VCacheDir   string
	RootDir     string
	PluginDir   string
}

// DefaultPaths 读取环境变量覆写（未设置时使用真实板端默认路径）。
func DefaultPaths() Paths {
	p := Paths{
		BoardConfig: envOr("FACTORY_BOARD_CONFIG", DefaultBoardConfigPath),
		BoardFile:   envOr("FACTORY_BOARD_FILE", DefaultBoardFilePath),
		RunDir:      envOr("FACTORY_RUN_DIR", DefaultRunDir),
		UserdataDir: envOr("FACTORY_USERDATA_DIR", DefaultUserdataDir),
		VCacheDir:   envOr("FACTORY_VCACHE_DIR", DefaultVCacheDir),
		RootDir:     envOr("FACTORY_ROOT_DIR", DefaultRootDir),
		PluginDir:   envOr("FACTORY_PLUGIN_DIR", DefaultPluginDir),
	}
	return p
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// InRoot 将绝对系统路径映射到 RootDir 之下（生产态 RootDir="/" 时原样返回）。
func (p Paths) InRoot(absPath string) string {
	root := strings.TrimSpace(p.RootDir)
	if root == "" || root == "/" {
		return absPath
	}
	cleaned := filepath.Clean(absPath)
	// 若路径已位于 UserdataDir/VCacheDir/RunDir/RootDir 下则不重复拼接
	for _, base := range []string{p.UserdataDir, p.VCacheDir, p.RunDir, root} {
		if base != "" && base != "/" && (cleaned == base || strings.HasPrefix(cleaned, base+string(filepath.Separator))) {
			return cleaned
		}
	}
	return filepath.Join(root, strings.TrimPrefix(cleaned, "/"))
}

// ResolveConfiguredPath 将配置中的 /userdata、/vcache、/run/factory-ctl 及系统路径映射到当前 Paths。
func (p Paths) ResolveConfiguredPath(raw string) string {
	cleaned := filepath.Clean(raw)
	if p.UserdataDir != "" && p.UserdataDir != DefaultUserdataDir {
		if cleaned == DefaultUserdataDir {
			return p.UserdataDir
		}
		if strings.HasPrefix(cleaned, DefaultUserdataDir+"/") {
			return filepath.Join(p.UserdataDir, strings.TrimPrefix(cleaned, DefaultUserdataDir+"/"))
		}
	}
	if p.VCacheDir != "" && p.VCacheDir != DefaultVCacheDir {
		if cleaned == DefaultVCacheDir {
			return p.VCacheDir
		}
		if strings.HasPrefix(cleaned, DefaultVCacheDir+"/") {
			return filepath.Join(p.VCacheDir, strings.TrimPrefix(cleaned, DefaultVCacheDir+"/"))
		}
	}
	if p.RunDir != "" && p.RunDir != DefaultRunDir {
		if cleaned == DefaultRunDir {
			return p.RunDir
		}
		if strings.HasPrefix(cleaned, DefaultRunDir+"/") {
			return filepath.Join(p.RunDir, strings.TrimPrefix(cleaned, DefaultRunDir+"/"))
		}
	}
	return p.InRoot(cleaned)
}

func (p Paths) ActiveFile() string        { return filepath.Join(p.RunDir, "active") }
func (p Paths) AgentEnabledFile() string  { return filepath.Join(p.RunDir, "agent-enabled") }
func (p Paths) ModeFile() string          { return filepath.Join(p.RunDir, "mode") }
func (p Paths) OverrideFile() string      { return filepath.Join(p.RunDir, "override.yaml") }
func (p Paths) RTCBootEpochFile() string  { return filepath.Join(p.RunDir, "rtc-boot-epoch") }
func (p Paths) PCAttachedFile() string    { return filepath.Join(p.RunDir, "pc-attached") }
func (p Paths) ResultsFile() string       { return filepath.Join(p.RunDir, "results.jsonl") }
func (p Paths) SummaryFile() string       { return filepath.Join(p.RunDir, "summary.json") }
func (p Paths) ScreenFile() string        { return filepath.Join(p.RunDir, "screen") }
func (p Paths) QCReportFile() string      { return filepath.Join(p.RunDir, "qc.json") }
func (p Paths) QCPassFile() string        { return filepath.Join(p.RunDir, "qc-pass.json") }
func (p Paths) AgingProgressFile() string { return filepath.Join(p.RunDir, "aging-progress.json") }
func (p Paths) AgingRunJSONFile() string  { return filepath.Join(p.RunDir, "aging.json") }
func (p Paths) FinishLockFile() string    { return filepath.Join(p.RunDir, "finish.lock") }
func (p Paths) QCLockFile() string        { return filepath.Join(p.RunDir, "qc.lock") }
func (p Paths) AgingLockFile() string     { return filepath.Join(p.RunDir, "aging.lock") }
func (p Paths) TestLockFile() string      { return filepath.Join(p.RunDir, "test.lock") }
func (p Paths) ProvisionLockFile() string { return filepath.Join(p.RunDir, "provision.lock") }
func (p Paths) AgentPIDFile() string      { return filepath.Join(p.RunDir, "agent.pid") }
func (p Paths) AutoPIDFile() string       { return filepath.Join(p.RunDir, "auto.pid") }
func (p Paths) QCScreenPIDFile() string   { return filepath.Join(p.RunDir, "qc-screen.pid") }
func (p Paths) AgingResultFile() string {
	return filepath.Join(p.UserdataDir, ".factory-ctl-aging.json")
}
func (p Paths) AgingFailFile() string {
	return filepath.Join(p.UserdataDir, ".factory-ctl-aging-fail.json")
}
func (p Paths) AgingCheckpointFile() string {
	return filepath.Join(p.UserdataDir, ".factory-ctl-aging-checkpoint.json")
}
func (p Paths) AgingShortRebootsFile() string {
	return filepath.Join(p.UserdataDir, ".factory-ctl-aging-short-reboots.json")
}
func (p Paths) QCFailFile() string      { return filepath.Join(p.UserdataDir, ".factory-ctl-qc-fail.json") }
func (p Paths) TokenFile() string       { return filepath.Join(p.UserdataDir, ".factory-ctl-token") }
func (p Paths) NVRWorkDir() string      { return filepath.Join(p.UserdataDir, "nvr") }
func (p Paths) CertsDir() string        { return filepath.Join(p.UserdataDir, "nvr", "certs") }
func (p Paths) RootCAFile() string      { return p.InRoot(DefaultRootCAPath) }
func (p Paths) FactoryTokenEtc() string { return p.InRoot("/etc/nvr/factory-token") }
