//go:build windows

package dhcpserver

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

var (
	modShell32          = syscall.NewLazyDLL("shell32.dll")
	procIsUserAnAdmin   = modShell32.NewProc("IsUserAnAdmin")
	procShellExecuteExW = modShell32.NewProc("ShellExecuteExW")
)

const (
	seeMaskNoCloseProcess = 0x00000040
	swHide                = 0
	createNoWindow        = 0x08000000

	fwRuleDHCP = "FactoryPC-DHCP-UDP67"
	fwRuleICMP = "FactoryPC-ICMPv4-Ping"
)

// shellExecuteInfoW 对应 Windows 64-bit SHELLEXECUTEINFOW（112 字节）。
type shellExecuteInfoW struct {
	cbSize       uint32
	fMask        uint32
	hwnd         uintptr
	lpVerb       *uint16
	lpFile       *uint16
	lpParameters *uint16
	lpDirectory  *uint16
	nShow        int32
	_            uint32
	hInstApp     uintptr
	lpIDList     uintptr
	lpClass      *uint16
	hkeyClass    uintptr
	dwHotKey     uint32
	_            uint32
	hIcon        uintptr
	hProcess     syscall.Handle
}

// IsAdmin 返回当前进程是否具有 Windows 管理员权限。
func IsAdmin() bool {
	r1, _, _ := procIsUserAnAdmin.Call()
	return r1 != 0
}

// FirewallRulesReady 免管理员权限只读检测两条内置防火墙入站规则是否均已存在。
func FirewallRulesReady() bool {
	if _, err := runNetsh("advfirewall", "firewall", "show", "rule", "name="+fwRuleDHCP); err != nil {
		return false
	}
	if _, err := runNetsh("advfirewall", "firewall", "show", "rule", "name="+fwRuleICMP); err != nil {
		return false
	}
	return true
}

// SetupNICAndFirewall 为直通网卡配置静态 IP（gateway=none）并幂等放行 DHCP/ICMP 防火墙。
// 若当前已是管理员直接执行；否则通过 ShellExecuteExW("runas") 仅弹一次 UAC 提权执行隐藏子命令。
func SetupNICAndFirewall(nic, ip, mask string) SetupResult {
	if err := validateSetupArgs(nic, ip, mask); err != nil {
		return SetupResult{OK: false, Error: err.Error()}
	}
	if IsAdmin() {
		return executeSetupSteps(nic, ip, mask)
	}

	exePath, err := os.Executable()
	if err != nil {
		return SetupResult{OK: false, Error: fmt.Sprintf("获取当前程序路径失败: %v", err)}
	}
	tmpFile, err := os.CreateTemp("", "factory-pc-nic-setup-*.json")
	if err != nil {
		return SetupResult{OK: false, Error: fmt.Sprintf("创建临时结果文件失败: %v", err)}
	}
	resPath := tmpFile.Name()
	_ = tmpFile.Close()
	defer func() { _ = os.Remove(resPath) }()

	params := fmt.Sprintf("--setup-nic-helper --nic %s --ip %s --mask %s --result-file %s",
		quoteWinArg(nic), quoteWinArg(ip), quoteWinArg(mask), quoteWinArg(resPath))

	verbPtr, _ := syscall.UTF16PtrFromString("runas")
	filePtr, _ := syscall.UTF16PtrFromString(exePath)
	paramPtr, _ := syscall.UTF16PtrFromString(params)
	dirPtr, _ := syscall.UTF16PtrFromString(filepath.Dir(exePath))

	sei := shellExecuteInfoW{
		cbSize:       uint32(unsafe.Sizeof(shellExecuteInfoW{})),
		fMask:        seeMaskNoCloseProcess,
		lpVerb:       verbPtr,
		lpFile:       filePtr,
		lpParameters: paramPtr,
		lpDirectory:  dirPtr,
		nShow:        swHide,
	}
	r1, _, e1 := procShellExecuteExW.Call(uintptr(unsafe.Pointer(&sei)))
	if r1 == 0 {
		if errorsIsCanceled(e1) {
			return SetupResult{OK: false, Error: "用户取消了管理员 UAC 授权"}
		}
		return SetupResult{OK: false, Error: fmt.Sprintf("请求管理员 UAC 授权失败: %v", e1)}
	}
	if sei.hProcess != 0 {
		defer func() { _ = syscall.CloseHandle(sei.hProcess) }()
		_, _ = syscall.WaitForSingleObject(sei.hProcess, 60_000)
	}

	raw, err := os.ReadFile(resPath)
	if err != nil || len(raw) == 0 {
		return SetupResult{OK: false, Error: "管理员子进程未返回执行结果，请确认 UAC 授权后重试"}
	}
	var out SetupResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return SetupResult{OK: false, Error: fmt.Sprintf("解析管理员配置结果失败: %v", err)}
	}
	return out
}

// RunSetupNICHelper 供隐藏提权子命令调用：执行 netsh 配静态 IP + 放行防火墙并将结果写入 resultFile。
func RunSetupNICHelper(nic, ip, mask, resultFile string) int {
	var res SetupResult
	if err := validateSetupArgs(nic, ip, mask); err != nil {
		res = SetupResult{OK: false, Error: err.Error()}
	} else {
		res = executeSetupSteps(nic, ip, mask)
	}
	if strings.TrimSpace(resultFile) != "" {
		if data, err := json.Marshal(res); err == nil {
			_ = os.WriteFile(resultFile, data, 0o600)
		}
	}
	if !res.OK {
		return 1
	}
	return 0
}

func executeSetupSteps(nic, ip, mask string) SetupResult {
	var steps []string

	// 1. 设静态 IP 且显式 gateway=none，绝不抢走 PC 访问公网 PKI 的默认路由
	addrCmd := []string{
		"interface", "ipv4", "set", "address",
		"name=" + nic,
		"source=static",
		"address=" + ip,
		"mask=" + mask,
		"gateway=none",
	}
	if out, err := runNetsh(addrCmd...); err != nil {
		return SetupResult{
			OK:    false,
			Error: fmt.Sprintf("配置网卡 %q 静态 IP (%s/%s) 失败: %v（%s）", nic, ip, mask, err, out),
			Steps: steps,
		}
	}
	steps = append(steps, fmt.Sprintf("已配置网卡 %s 静态 IP %s / %s（gateway=none）", nic, ip, mask))

	// 1b. 清空直连网卡残留 DNS 并调高跃点数，避免双有线网卡下与办公外网争抢 DNS 或路由优先级
	if out, err := runNetsh(
		"interface", "ipv4", "set", "dnsservers",
		"name="+nic, "source=static", "address=none",
	); err == nil {
		steps = append(steps, fmt.Sprintf("已清空网卡 %s DNS（仅直连板端使用）", nic))
	} else {
		steps = append(steps, fmt.Sprintf("提示：清空网卡 %s DNS 未生效（%s）", nic, out))
	}
	if out, err := runNetsh(
		"interface", "ipv4", "set", "interface",
		"interface="+nic, "metric=5000",
	); err == nil {
		steps = append(steps, fmt.Sprintf("已将网卡 %s 跃点数调高至 5000（降低外网路由优先级）", nic))
	} else {
		steps = append(steps, fmt.Sprintf("提示：设置网卡 %s 跃点数未生效（%s）", nic, out))
	}

	// 2. 幂等放行入站 UDP 67（DHCP）
	_, _ = runNetsh("advfirewall", "firewall", "delete", "rule", "name="+fwRuleDHCP)
	if out, err := runNetsh(
		"advfirewall", "firewall", "add", "rule",
		"name="+fwRuleDHCP, "dir=in", "action=allow",
		"protocol=UDP", "localport=67", "profile=any",
	); err != nil {
		return SetupResult{
			OK:    false,
			Error: fmt.Sprintf("放行防火墙 UDP 67 失败: %v（%s）", err, out),
			Steps: steps,
		}
	}
	steps = append(steps, "已放行 Windows 防火墙入站规则 "+fwRuleDHCP+"（UDP 67）")

	// 3. 幂等放行入站 ICMPv4 Echo（确保板端 eth/usbeth 产测 ping 网关 0 丢包）
	_, _ = runNetsh("advfirewall", "firewall", "delete", "rule", "name="+fwRuleICMP)
	if out, err := runNetsh(
		"advfirewall", "firewall", "add", "rule",
		"name="+fwRuleICMP, "dir=in", "action=allow",
		"protocol=icmpv4:8,any", "profile=any",
	); err != nil {
		return SetupResult{
			OK:    false,
			Error: fmt.Sprintf("放行防火墙 ICMPv4 Ping 失败: %v（%s）", err, out),
			Steps: steps,
		}
	}
	steps = append(steps, "已放行 Windows 防火墙入站规则 "+fwRuleICMP+"（ICMPv4 Ping）")

	return SetupResult{OK: true, Steps: steps}
}

func runNetsh(args ...string) (string, error) {
	cmd := exec.Command("netsh", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNoWindow}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func validateSetupArgs(nic, ip, mask string) error {
	if strings.TrimSpace(nic) == "" {
		return fmt.Errorf("网卡名称不能为空")
	}
	if net.ParseIP(strings.TrimSpace(ip)).To4() == nil {
		return fmt.Errorf("无效 IPv4 地址: %q", ip)
	}
	maskIP := net.ParseIP(strings.TrimSpace(mask)).To4()
	if maskIP == nil {
		return fmt.Errorf("无效子网掩码: %q", mask)
	}
	ones, bits := net.IPMask(maskIP).Size()
	if bits != 32 || ones < 16 || ones > 30 {
		return fmt.Errorf("无效子网掩码: %q", mask)
	}
	return nil
}

func quoteWinArg(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
}

func errorsIsCanceled(err error) bool {
	if errno, ok := err.(syscall.Errno); ok {
		return errno == 1223 // ERROR_CANCELLED
	}
	return false
}
