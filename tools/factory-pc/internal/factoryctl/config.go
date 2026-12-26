package factoryctl

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"factory-pc/internal/proto"
)

// BoardConfig 对应 /etc/nvr/factory-board.yaml 的完整声明式配置。
type BoardConfig struct {
	SchemaVersion int                 `yaml:"schema_version"`
	Board         string              `yaml:"board"`
	OSFamily      string              `yaml:"os_family"`
	InitSystem    string              `yaml:"init_system"`
	AgentKey      string              `yaml:"agent_key,omitempty"`
	Capabilities  CapabilitiesConfig  `yaml:"capabilities"`
	VendorStorage VendorStorageConfig `yaml:"vendor_storage"`
	LED           LEDConfig           `yaml:"led"`
	Hardware      HardwareConfig      `yaml:"hardware"`
	PCBAItems     []string            `yaml:"pcba_items"`
	SkipItems     []string            `yaml:"skip_items,omitempty"`
	Aging         AgingConfig         `yaml:"aging"`
	QC            QCConfig            `yaml:"qc"`
	Finish        FinishConfig        `yaml:"finish"`

	// HasOverride 在检测到 /run/factory-ctl/override.yaml 时置为 true（finish 硬门禁据此阻断出货）。
	HasOverride bool `yaml:"-"`
}

type CapabilitiesConfig struct {
	MACCount          int    `yaml:"mac_count"`
	SNPrefix          string `yaml:"sn_prefix"`
	ManualQCConfirm   bool   `yaml:"manual_qc_confirm"`
	QCTimeoutSec      int    `yaml:"qc_timeout_sec"`
	AutoFinish        bool   `yaml:"auto_finish"`
	AutoFinishWaitSec int    `yaml:"auto_finish_wait_sec"`
	HasDisplay        bool   `yaml:"has_display"`
	HasRTCBattery     bool   `yaml:"has_rtc_battery"`
	HasVCache         bool   `yaml:"has_vcache"`
	RequireCert       bool   `yaml:"require_cert"`
	RequireTEE        bool   `yaml:"require_tee"`
	RequireQC         bool   `yaml:"require_qc"`
}

// ToProto 转换为 HTTP GET /api/v1/status 对外暴露的能力摘要。
func (c CapabilitiesConfig) ToProto() proto.Capabilities {
	return proto.Capabilities{
		MACCount:        c.MACCount,
		SNPrefix:        strings.ToUpper(strings.TrimSpace(c.SNPrefix)),
		ManualQCConfirm: c.ManualQCConfirm,
		QCTimeoutSec:    c.QCTimeoutSec,
		AutoFinish:      c.AutoFinish,
		HasDisplay:      c.HasDisplay,
		HasRTCBattery:   c.HasRTCBattery,
	}
}

type VendorStorageConfig struct {
	Bin               string   `yaml:"bin"`
	Device            string   `yaml:"device"`
	StageItemID       string   `yaml:"stage_item_id"`
	FlushBlockDevices []string `yaml:"flush_block_devices"`
}

type LEDConfig struct {
	SysfsDir string `yaml:"sysfs_dir"`
}

type EthConfig struct {
	Iface        string `yaml:"iface"`
	MinSpeedMbps int    `yaml:"min_speed_mbps"`
	PingTarget   string `yaml:"ping_target"`
	PingCount    int    `yaml:"ping_count"`
	PingTries    int    `yaml:"ping_tries"`
	DHCPWaitSec  int    `yaml:"dhcp_wait_sec"`
}

type EthSecondaryConfig struct {
	Drivers      []string `yaml:"drivers"`
	MinSpeedMbps int      `yaml:"min_speed_mbps"`
	PingTarget   string   `yaml:"ping_target"`
	PingCount    int      `yaml:"ping_count"`
	PingTries    int      `yaml:"ping_tries"`
	DHCPWaitSec  int      `yaml:"dhcp_wait_sec"`
}

type SATAConfig struct {
	Mode        string `yaml:"mode"` // native_ahci | jms578_uas | nvme | none
	MinReadMbps int    `yaml:"min_read_mbps"`
}

type USBConfig struct {
	MinPorts    int `yaml:"min_ports"`
	MinReadMbps int `yaml:"min_read_mbps"`
}

type TFConfig struct {
	Required    bool `yaml:"required"`
	MinReadMbps int  `yaml:"min_read_mbps"`
}

type RTCConfig struct {
	Dev         string   `yaml:"dev"`
	Drivers     []string `yaml:"drivers"`
	MinEpoch    int64    `yaml:"min_epoch"`
	TickWaitSec int      `yaml:"tick_wait_sec"`
}

type NPUConfig struct {
	Bin       string `yaml:"bin"`
	Model     string `yaml:"model"`
	CoreCount int    `yaml:"core_count"`
	Loops     int    `yaml:"loops"`
}

type WatchdogConfig struct {
	SysfsState   string `yaml:"sysfs_state"`
	ExpectActive bool   `yaml:"expect_active"`
}

type IPCQCConfig struct {
	Bin            string   `yaml:"bin"`
	TimeoutSec     int      `yaml:"timeout_sec"`
	HasDisplay     bool     `yaml:"has_display"`
	RotateDeg      int      `yaml:"rotate_deg"`
	HasSensor      bool     `yaml:"has_sensor"`
	SensorDriver   string   `yaml:"sensor_driver"`
	SensorWidth    int      `yaml:"sensor_width"`
	SensorHeight   int      `yaml:"sensor_height"`
	SensorFormat   string   `yaml:"sensor_format"`
	HasTF          bool     `yaml:"has_tf"`
	TFRequired     bool     `yaml:"tf_required"`
	HasAudio       bool     `yaml:"has_audio"`
	AudioRMSMin    int      `yaml:"audio_rms_min"`
	HasMotor       bool     `yaml:"has_motor"`
	MotorPanGPIOs  []int    `yaml:"motor_pan_gpios"`
	MotorTiltGPIOs []int    `yaml:"motor_tilt_gpios"`
	HasIRCut       bool     `yaml:"has_ircut"`
	IRCutGPIOs     []int    `yaml:"ircut_gpios"`
	HasLEDs        bool     `yaml:"has_leds"`
	LEDNames       []string `yaml:"led_names"`
	KeyMode        string   `yaml:"key_mode"`
}

type HardwareConfig struct {
	DDRMinMB               int                 `yaml:"ddr_min_mb"`
	DDRTestMB              int                 `yaml:"ddr_test_mb"`
	DDRTestLoops           int                 `yaml:"ddr_test_loops"`
	EMMCMinGB              int                 `yaml:"emmc_min_gb"`
	EMMCRWTestMB           int                 `yaml:"emmc_rw_test_mb"`
	ThermalMaxC            int                 `yaml:"thermal_max_c"`
	PMICCompatiblePatterns []string            `yaml:"pmic_compatible_patterns"`
	EthPrimary             EthConfig           `yaml:"eth_primary"`
	EthSecondary           *EthSecondaryConfig `yaml:"eth_secondary,omitempty"`
	SATA                   *SATAConfig         `yaml:"sata,omitempty"`
	USB2                   *USBConfig          `yaml:"usb2,omitempty"`
	USB3                   *USBConfig          `yaml:"usb3,omitempty"`
	TF                     *TFConfig           `yaml:"tf,omitempty"`
	RTC                    *RTCConfig          `yaml:"rtc,omitempty"`
	NPU                    *NPUConfig          `yaml:"npu,omitempty"`
	Watchdog               *WatchdogConfig     `yaml:"watchdog,omitempty"`
	IPCQC                  *IPCQCConfig        `yaml:"ipc_qc,omitempty"`
	HDMIRequired           bool                `yaml:"hdmi_required"`
}

type AgingLoadConfig struct {
	Name            string   `yaml:"name"`
	Cmd             []string `yaml:"cmd"`
	Workers         int      `yaml:"workers"`
	RoundTimeoutSec int      `yaml:"round_timeout_sec"`
	StallTimeoutSec int      `yaml:"stall_timeout_sec"`
}

type AgingConfig struct {
	Minutes               int               `yaml:"minutes"`
	MaxTempC              int               `yaml:"max_temp_c"`
	CheckpointFirstSec    int               `yaml:"checkpoint_first_sec"`
	CheckpointIntervalSec int               `yaml:"checkpoint_interval_sec"`
	MaxShortReboots       int               `yaml:"max_short_reboots"`
	Loads                 []AgingLoadConfig `yaml:"loads"`
}

type QCConfig struct {
	Mode           string   `yaml:"mode"` // builtin_items | external_qc
	ItemTimeoutSec int      `yaml:"item_timeout_sec"`
	Items          []string `yaml:"items"`
}

type FinishConfig struct {
	VerifyRootLocked   bool     `yaml:"verify_root_locked"`
	RequireSSHKeyOnly  bool     `yaml:"require_ssh_key_only"`
	RequireVCacheMount bool     `yaml:"require_vcache_mount"`
	ResetMachineID     bool     `yaml:"reset_machine_id"`
	VacuumJournal      bool     `yaml:"vacuum_journal"`
	CleanSSHHostKeys   bool     `yaml:"clean_ssh_host_keys"`
	CleanPaths         []string `yaml:"clean_paths"`
	PreservePaths      []string `yaml:"preserve_paths"`
}

// LoadBoardConfig 读取 /etc/nvr/board 与 /etc/nvr/factory-board.yaml，强校验板型一致，
// 并叠加可选 tmpfs 调试覆盖 /run/factory-ctl/override.yaml（存在时标记 HasOverride=true）。
func LoadBoardConfig(paths Paths) (*BoardConfig, error) {
	boardRaw, err := os.ReadFile(paths.BoardFile)
	if err != nil {
		return nil, fmt.Errorf("read board file %s: %w", paths.BoardFile, err)
	}
	boardName := strings.TrimSpace(strings.ReplaceAll(string(boardRaw), "\x00", ""))
	if boardName == "" {
		return nil, fmt.Errorf("board file %s is empty", paths.BoardFile)
	}

	raw, err := os.ReadFile(paths.BoardConfig)
	if err != nil {
		return nil, fmt.Errorf("read board config %s: %w", paths.BoardConfig, err)
	}
	var cfg BoardConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse board config %s: %w", paths.BoardConfig, err)
	}
	if cfg.SchemaVersion != 1 {
		return nil, fmt.Errorf("unsupported schema_version %d in %s", cfg.SchemaVersion, paths.BoardConfig)
	}
	cfg.Board = strings.TrimSpace(cfg.Board)
	if cfg.Board == "" {
		return nil, fmt.Errorf("missing board field in %s", paths.BoardConfig)
	}
	if cfg.Board != boardName {
		return nil, fmt.Errorf("board mismatch: %s has %q, config %s has %q",
			paths.BoardFile, boardName, paths.BoardConfig, cfg.Board)
	}
	if strings.TrimSpace(cfg.OSFamily) == "" {
		return nil, fmt.Errorf("missing os_family in %s", paths.BoardConfig)
	}

	// 可选 tmpfs 调试覆盖：存在即记录 HasOverride=true（finish 门禁据此硬阻断）
	overridePath := paths.OverrideFile()
	if ovRaw, ovErr := os.ReadFile(overridePath); ovErr == nil {
		cfg.HasOverride = true
		if len(strings.TrimSpace(string(ovRaw))) > 0 {
			if err := yaml.Unmarshal(ovRaw, &cfg); err != nil {
				return nil, fmt.Errorf("parse override config %s: %w", overridePath, err)
			}
			// 覆盖文件不得篡改板型一致性
			if strings.TrimSpace(cfg.Board) != boardName {
				return nil, fmt.Errorf("override.yaml changed board from %q to %q", boardName, cfg.Board)
			}
		}
	} else if !errors.Is(ovErr, os.ErrNotExist) {
		return nil, fmt.Errorf("read override config %s: %w", overridePath, ovErr)
	}

	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *BoardConfig) applyDefaults() {
	c.OSFamily = strings.TrimSpace(c.OSFamily)
	if strings.TrimSpace(c.InitSystem) == "" {
		c.InitSystem = "auto"
	}
	c.Capabilities.SNPrefix = strings.ToUpper(strings.TrimSpace(c.Capabilities.SNPrefix))
	if c.Capabilities.QCTimeoutSec <= 0 {
		if c.QC.Mode == "external_qc" {
			c.Capabilities.QCTimeoutSec = 330
		} else {
			c.Capabilities.QCTimeoutSec = 90
		}
	}
	if c.Capabilities.AutoFinishWaitSec <= 0 {
		c.Capabilities.AutoFinishWaitSec = 20
	}
	if strings.TrimSpace(c.VendorStorage.Bin) == "" {
		c.VendorStorage.Bin = "/usr/local/sbin/vendor_storage"
	}
	if strings.TrimSpace(c.VendorStorage.Device) == "" {
		c.VendorStorage.Device = "/dev/vendor_storage"
	}
	if strings.TrimSpace(c.VendorStorage.StageItemID) == "" {
		c.VendorStorage.StageItemID = "VENDOR_CUSTOM_ID_20"
	}
	if c.Hardware.EMMCRWTestMB <= 0 {
		c.Hardware.EMMCRWTestMB = 32
	}
	if c.Hardware.DDRTestLoops <= 0 {
		c.Hardware.DDRTestLoops = 1
	}
	if c.Hardware.ThermalMaxC <= 0 {
		c.Hardware.ThermalMaxC = 80
	}
	if c.Hardware.EthPrimary.PingCount <= 0 {
		c.Hardware.EthPrimary.PingCount = 20
	}
	if c.Hardware.EthPrimary.PingTries <= 0 {
		c.Hardware.EthPrimary.PingTries = 3
	}
	if c.Hardware.EthPrimary.DHCPWaitSec <= 0 {
		c.Hardware.EthPrimary.DHCPWaitSec = 60
	}
	if c.Hardware.EthSecondary != nil {
		if c.Hardware.EthSecondary.PingCount <= 0 {
			c.Hardware.EthSecondary.PingCount = 20
		}
		if c.Hardware.EthSecondary.PingTries <= 0 {
			c.Hardware.EthSecondary.PingTries = 3
		}
		if c.Hardware.EthSecondary.DHCPWaitSec <= 0 {
			c.Hardware.EthSecondary.DHCPWaitSec = 60
		}
	}
	if c.Hardware.RTC != nil {
		if strings.TrimSpace(c.Hardware.RTC.Dev) == "" {
			c.Hardware.RTC.Dev = "rtc0"
		}
		if c.Hardware.RTC.MinEpoch <= 0 {
			c.Hardware.RTC.MinEpoch = 1767225600
		}
		if c.Hardware.RTC.TickWaitSec <= 0 {
			c.Hardware.RTC.TickWaitSec = 2
		}
	}
	if c.Hardware.NPU != nil {
		if c.Hardware.NPU.CoreCount <= 0 {
			c.Hardware.NPU.CoreCount = 1
		}
		if c.Hardware.NPU.Loops <= 0 {
			c.Hardware.NPU.Loops = 10
		}
	}
	if c.Aging.Minutes <= 0 {
		c.Aging.Minutes = 120
	}
	if c.Aging.MaxTempC <= 0 {
		c.Aging.MaxTempC = 85
	}
	if c.Aging.CheckpointFirstSec <= 0 {
		c.Aging.CheckpointFirstSec = 60
	}
	if c.Aging.CheckpointIntervalSec <= 0 {
		c.Aging.CheckpointIntervalSec = 300
	}
	if c.Aging.MaxShortReboots <= 0 {
		c.Aging.MaxShortReboots = 3
	}
	for i := range c.Aging.Loads {
		if c.Aging.Loads[i].Workers <= 0 {
			c.Aging.Loads[i].Workers = 1
		}
		if c.Aging.Loads[i].RoundTimeoutSec <= 0 {
			c.Aging.Loads[i].RoundTimeoutSec = 300
		}
		if c.Aging.Loads[i].StallTimeoutSec <= 0 {
			c.Aging.Loads[i].StallTimeoutSec = c.Aging.Loads[i].RoundTimeoutSec + 60
		}
	}
	if strings.TrimSpace(c.QC.Mode) == "" {
		c.QC.Mode = "builtin_items"
	}
	if c.QC.ItemTimeoutSec <= 0 {
		if c.QC.Mode == "external_qc" {
			c.QC.ItemTimeoutSec = 300
		} else {
			c.QC.ItemTimeoutSec = 20
		}
	}
	if len(c.Finish.PreservePaths) == 0 {
		c.Finish.PreservePaths = []string{
			"/userdata/nvr/certs",
			"/userdata/nvr/secrets/pki",
			"/root/.ssh/authorized_keys",
		}
	}
}

// Validate 校验板级配置合法性。
func (c *BoardConfig) Validate() error {
	if c.Capabilities.MACCount < 1 || c.Capabilities.MACCount > 2 {
		return fmt.Errorf("invalid capabilities.mac_count=%d (must be 1 or 2)", c.Capabilities.MACCount)
	}
	switch c.QC.Mode {
	case "builtin_items", "external_qc":
	default:
		return fmt.Errorf("invalid qc.mode=%q", c.QC.Mode)
	}
	if c.QC.Mode == "external_qc" && (c.Hardware.IPCQC == nil || strings.TrimSpace(c.Hardware.IPCQC.Bin) == "") {
		return errors.New("qc.mode=external_qc requires hardware.ipc_qc.bin")
	}
	return nil
}

// IsSkipped 检查某测试项是否被调试配置跳过。
func (c *BoardConfig) IsSkipped(item string) bool {
	for _, s := range c.SkipItems {
		if strings.TrimSpace(s) == item {
			return true
		}
	}
	return false
}
