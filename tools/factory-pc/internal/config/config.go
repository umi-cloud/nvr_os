package config

import (
	"fmt"
	"net"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"factory-pc/internal/dhcpserver"
	"factory-pc/internal/proto"
)

const (
	DefaultPKIURL       = "https://api.vis.chinac.net/api/v3/pki/factory/sign"
	DefaultListenAddr   = "127.0.0.1:18090"
	DefaultLogDir       = "logs"
	DefaultFinishAction = "poweroff"
	DefaultPollSec      = 2
)

// DHCPConfig 为可选内置 DHCPv4 服务配置（默认关闭，完全兼容既有配置）。
type DHCPConfig struct {
	Enabled    bool   `yaml:"enabled"`
	Interface  string `yaml:"interface"`
	ServerIP   string `yaml:"server_ip"`
	SubnetMask string `yaml:"subnet_mask"`
	PoolStart  string `yaml:"pool_start"`
	PoolEnd    string `yaml:"pool_end"`
	LeaseSec   int    `yaml:"lease_sec"`
}

// Config 为方案 B（零 SSH 私钥）PC 产测工装配置，对应 factory-pc.yaml。
// FactoryToken 仅驻留内存，绝不写入日志或 CSV，也不发往主板。
type Config struct {
	PKIURL       string     `yaml:"pki_url"`
	PKICAPath    string     `yaml:"pki_ca_path"`
	FactoryToken string     `yaml:"factory_token"`
	AgentPort    int        `yaml:"agent_port"`
	FactoryKey   string     `yaml:"factory_key"`
	TargetIP     string     `yaml:"target_ip"`
	ScanCIDRs    []string   `yaml:"scan_cidrs"`
	ListenAddr   string     `yaml:"listen_addr"`
	LogDir       string     `yaml:"log_dir"`
	PoolFile     string     `yaml:"pool_file"`
	FinishAction string     `yaml:"finish_action"`
	Operator     string     `yaml:"operator"`
	PollInterval int        `yaml:"poll_interval_sec"`
	AutoOpenWeb  *bool      `yaml:"auto_open_web"`
	DHCP         DHCPConfig `yaml:"dhcp"`
}

// Default 返回带安全默认值的配置。
func Default() Config {
	autoOpen := true
	return Config{
		PKIURL:       DefaultPKIURL,
		AgentPort:    proto.DefaultAgentPort,
		ListenAddr:   DefaultListenAddr,
		LogDir:       DefaultLogDir,
		FinishAction: DefaultFinishAction,
		PollInterval: DefaultPollSec,
		AutoOpenWeb:  &autoOpen,
		DHCP: DHCPConfig{
			Enabled:    false,
			ServerIP:   dhcpserver.DefaultServerIP,
			SubnetMask: dhcpserver.DefaultSubnetMask,
			PoolStart:  dhcpserver.DefaultPoolStart,
			PoolEnd:    dhcpserver.DefaultPoolEnd,
			LeaseSec:   dhcpserver.DefaultLeaseSec,
		},
	}
}

// Load 从 YAML 文件加载配置；文件不存在时返回默认配置以便先起界面再配。
func Load(path string) (Config, error) {
	cfg := Default()
	if strings.TrimSpace(path) == "" {
		return cfg, cfg.Validate()
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, cfg.Validate()
		}
		return cfg, fmt.Errorf("读取配置文件失败: %w", err)
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("解析配置文件失败: %w", err)
	}
	cfg.applyDefaults()
	return cfg, cfg.Validate()
}

func (c *Config) applyDefaults() {
	if strings.TrimSpace(c.PKIURL) == "" {
		c.PKIURL = DefaultPKIURL
	}
	if c.AgentPort <= 0 {
		c.AgentPort = proto.DefaultAgentPort
	}
	if strings.TrimSpace(c.ListenAddr) == "" {
		c.ListenAddr = DefaultListenAddr
	}
	if strings.TrimSpace(c.LogDir) == "" {
		c.LogDir = DefaultLogDir
	}
	if strings.TrimSpace(c.FinishAction) == "" {
		c.FinishAction = DefaultFinishAction
	}
	if c.PollInterval <= 0 {
		c.PollInterval = DefaultPollSec
	}
	if c.AutoOpenWeb == nil {
		v := true
		c.AutoOpenWeb = &v
	}
	if strings.TrimSpace(c.DHCP.ServerIP) == "" {
		c.DHCP.ServerIP = dhcpserver.DefaultServerIP
	}
	if strings.TrimSpace(c.DHCP.SubnetMask) == "" {
		c.DHCP.SubnetMask = dhcpserver.DefaultSubnetMask
	}
	if strings.TrimSpace(c.DHCP.PoolStart) == "" {
		c.DHCP.PoolStart = dhcpserver.DefaultPoolStart
	}
	if strings.TrimSpace(c.DHCP.PoolEnd) == "" {
		c.DHCP.PoolEnd = dhcpserver.DefaultPoolEnd
	}
	if c.DHCP.LeaseSec <= 0 {
		c.DHCP.LeaseSec = dhcpserver.DefaultLeaseSec
	}
}

// Validate 校验安全红线：Web 大屏禁止监听非回环地址，finish_action 与网段合法。
func (c Config) Validate() error {
	host, _, err := net.SplitHostPort(c.ListenAddr)
	if err != nil {
		return fmt.Errorf("无效 listen_addr %q: %w", c.ListenAddr, err)
	}
	if host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return fmt.Errorf("安全红线：listen_addr 仅允许回环地址（127.0.0.1 / localhost），当前为 %q", c.ListenAddr)
	}
	if c.AgentPort <= 0 || c.AgentPort > 65535 {
		return fmt.Errorf("无效 agent_port: %d", c.AgentPort)
	}
	switch c.FinishAction {
	case "none", "poweroff", "reboot":
	default:
		return fmt.Errorf("无效 finish_action %q（仅支持 none / poweroff / reboot）", c.FinishAction)
	}
	for _, cidr := range c.ScanCIDRs {
		if _, _, err := net.ParseCIDR(strings.TrimSpace(cidr)); err != nil {
			return fmt.Errorf("无效 scan_cidrs 项 %q: %w", cidr, err)
		}
	}
	if _, err := dhcpserver.ValidateOptions(dhcpserver.Options{
		Interface:  c.DHCP.Interface,
		ServerIP:   c.DHCP.ServerIP,
		SubnetMask: c.DHCP.SubnetMask,
		PoolStart:  c.DHCP.PoolStart,
		PoolEnd:    c.DHCP.PoolEnd,
		LeaseSec:   c.DHCP.LeaseSec,
	}); err != nil {
		return fmt.Errorf("dhcp 配置无效: %w", err)
	}
	if c.DHCP.Enabled && strings.TrimSpace(c.DHCP.Interface) == "" {
		return fmt.Errorf("dhcp.enabled 为 true 时必须指定 dhcp.interface")
	}
	return nil
}
