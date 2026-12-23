package web

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"factory-pc/internal/dhcpserver"
)

var prefsMu sync.Mutex

// UIPrefs 为持久化至 <log_dir>/ui-prefs.json 的产线界面偏好（绝不保存 factory_token）。
type UIPrefs struct {
	Operator      string             `json:"operator,omitempty"`
	InputMode     string             `json:"input_mode,omitempty"`
	SoundEnabled  *bool              `json:"sound_enabled,omitempty"`
	DHCPAutoStart bool               `json:"dhcp_auto_start"`
	DHCP          dhcpserver.Options `json:"dhcp"`
}

func defaultPrefs() UIPrefs {
	soundOn := true
	return UIPrefs{
		InputMode:     "", // 留空表示未手工指定，首次导入号池时可自动切换号池模式
		SoundEnabled:  &soundOn,
		DHCPAutoStart: true,
		DHCP: dhcpserver.Options{
			ServerIP:   dhcpserver.DefaultServerIP,
			SubnetMask: dhcpserver.DefaultSubnetMask,
			PoolStart:  dhcpserver.DefaultPoolStart,
			PoolEnd:    dhcpserver.DefaultPoolEnd,
			LeaseSec:   dhcpserver.DefaultLeaseSec,
		},
	}
}

func prefsPath(logDir string) string {
	dir := strings.TrimSpace(logDir)
	if dir == "" {
		dir = "logs"
	}
	return filepath.Join(dir, "ui-prefs.json")
}

// LoadPrefs 读取本地界面偏好；文件不存在或损坏时安全回退默认值。
func LoadPrefs(logDir string) UIPrefs {
	prefsMu.Lock()
	defer prefsMu.Unlock()

	p := defaultPrefs()
	raw, err := os.ReadFile(prefsPath(logDir))
	if err != nil {
		return p
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return defaultPrefs()
	}
	if p.SoundEnabled == nil {
		on := true
		p.SoundEnabled = &on
	}
	if p.DHCP.ServerIP == "" {
		p.DHCP.ServerIP = dhcpserver.DefaultServerIP
	}
	if p.DHCP.SubnetMask == "" {
		p.DHCP.SubnetMask = dhcpserver.DefaultSubnetMask
	}
	if p.DHCP.PoolStart == "" {
		p.DHCP.PoolStart = dhcpserver.DefaultPoolStart
	}
	if p.DHCP.PoolEnd == "" {
		p.DHCP.PoolEnd = dhcpserver.DefaultPoolEnd
	}
	if p.DHCP.LeaseSec <= 0 {
		p.DHCP.LeaseSec = dhcpserver.DefaultLeaseSec
	}
	return p
}

// SavePrefs 线程安全原子写入本地界面偏好（唯一临时文件写完关闭再重命名，避免 Windows 共享冲突）。
func SavePrefs(logDir string, p UIPrefs) error {
	prefsMu.Lock()
	defer prefsMu.Unlock()

	fp := prefsPath(logDir)
	dir := filepath.Dir(fp)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".ui-prefs-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, fp); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}
