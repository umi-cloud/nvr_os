//go:build !windows

package dhcpserver

import (
	"encoding/json"
	"os"
	"runtime"
	"strings"
)

// IsAdmin 非 Windows 平台返回是否 root（uid == 0）。
func IsAdmin() bool {
	return os.Geteuid() == 0
}

// FirewallRulesReady 非 Windows 平台无需配置 Windows 防火墙，直接返回 true。
func FirewallRulesReady() bool {
	return true
}

// SetupNICAndFirewall 非 Windows 平台不支持 netsh 一键配置。
func SetupNICAndFirewall(_, _, _ string) SetupResult {
	return SetupResult{
		OK:    false,
		Error: "一键配置网卡与防火墙仅支持 Windows（当前平台：" + runtime.GOOS + "）",
	}
}

// RunSetupNICHelper 非 Windows 平台占位实现。
func RunSetupNICHelper(_, _, _, resultFile string) int {
	res := SetupNICAndFirewall("", "", "")
	if strings.TrimSpace(resultFile) != "" {
		if data, err := json.Marshal(res); err == nil {
			_ = os.WriteFile(resultFile, data, 0o600)
		}
	}
	return 1
}
