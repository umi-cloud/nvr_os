package config

import (
	"fmt"
	"net"
	"os"
	"strings"

	"gopkg.in/yaml.v3"

	"factory-pc/internal/proto"
)

const (
	DefaultPKIURL       = "https://api.vis.chinac.net/api/v3/pki/factory/sign"
	DefaultListenAddr   = "127.0.0.1:18090"
	DefaultLogDir       = "logs"
	DefaultFinishAction = "none"
	DefaultPollSec      = 2
)

// Config 为方案 B（零 SSH 私钥）PC 产测工装配置，对应 factory-pc.yaml。
// FactoryToken 仅驻留内存，绝不写入日志或 CSV，也不发往主板。
type Config struct {
	PKIURL       string   `yaml:"pki_url"`
	PKICAPath    string   `yaml:"pki_ca_path"`
	FactoryToken string   `yaml:"factory_token"`
	AgentPort    int      `yaml:"agent_port"`
	FactoryKey   string   `yaml:"factory_key"`
	TargetIP     string   `yaml:"target_ip"`
	ScanCIDRs    []string `yaml:"scan_cidrs"`
	ListenAddr   string   `yaml:"listen_addr"`
	LogDir       string   `yaml:"log_dir"`
	PoolFile     string   `yaml:"pool_file"`
	FinishAction string   `yaml:"finish_action"`
	Operator     string   `yaml:"operator"`
	PollInterval int      `yaml:"poll_interval_sec"`
	AutoOpenWeb  *bool    `yaml:"auto_open_web"`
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
	return nil
}
