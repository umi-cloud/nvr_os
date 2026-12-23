//go:build windows

package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

func appBrowserCandidates() []string {
	pf86 := os.Getenv("ProgramFiles(x86)")
	pf := os.Getenv("ProgramFiles")
	localApp := os.Getenv("LOCALAPPDATA")
	var out []string
	add := func(base string, elems ...string) {
		if base == "" {
			return
		}
		out = append(out, filepath.Join(append([]string{base}, elems...)...))
	}
	// Edge 优先（Win10/Win11 内置），其次 Chrome
	add(pf86, "Microsoft", "Edge", "Application", "msedge.exe")
	add(pf, "Microsoft", "Edge", "Application", "msedge.exe")
	add(localApp, "Microsoft", "Edge", "Application", "msedge.exe")
	add(pf, "Google", "Chrome", "Application", "chrome.exe")
	add(pf86, "Google", "Chrome", "Application", "chrome.exe")
	add(localApp, "Google", "Chrome", "Application", "chrome.exe")
	return out
}

func appBrowserCommandNames() []string {
	return []string{"msedge.exe", "chrome.exe"}
}

func openDefaultBrowser(url string) {
	cmd := exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	if err := cmd.Start(); err != nil {
		log.Printf("打开默认浏览器失败: %v", err)
		return
	}
	go func() { _ = cmd.Wait() }()
}

const (
	mbOK        = 0x00000000
	mbIconError = 0x00000010
	mbIconInfo  = 0x00000040
)

func showMessageBox(title, message string, flags uint32) {
	user32 := syscall.NewLazyDLL("user32.dll")
	msgBox := user32.NewProc("MessageBoxW")
	titlePtr, err := syscall.UTF16PtrFromString(title)
	if err != nil {
		return
	}
	msgPtr, err := syscall.UTF16PtrFromString(message)
	if err != nil {
		return
	}
	_, _, _ = msgBox.Call(
		0,
		uintptr(unsafe.Pointer(msgPtr)),
		uintptr(unsafe.Pointer(titlePtr)),
		uintptr(flags),
	)
}

func showErrorDialog(title, message string) {
	showMessageBox(title, message, mbOK|mbIconError)
}

func showInfoDialog(title, message string) {
	showMessageBox(title, message, mbOK|mbIconInfo)
}

const swRestore = 9

// isBrowserWindowClass 仅匹配浏览器顶层窗口类，排除资源管理器（CabinetWClass/ExploreWClass）与通用对话框（#32770）。
func isBrowserWindowClass(cls string) bool {
	switch cls {
	case "CabinetWClass", "ExploreWClass", "#32770":
		return false
	case "MozillaWindowClass", "ApplicationFrameWindow":
		return true
	}
	return strings.HasPrefix(cls, "Chrome_WidgetWin")
}

// focusExistingWindow 查找标题包含 titleSubstr 的可见浏览器顶层窗口并还原置顶。
func focusExistingWindow(titleSubstr string) bool {
	if strings.TrimSpace(titleSubstr) == "" {
		return false
	}
	user32 := syscall.NewLazyDLL("user32.dll")
	procEnumWindows := user32.NewProc("EnumWindows")
	procIsWindowVisible := user32.NewProc("IsWindowVisible")
	procGetClassNameW := user32.NewProc("GetClassNameW")
	procGetWindowTextW := user32.NewProc("GetWindowTextW")
	procIsIconic := user32.NewProc("IsIconic")
	procShowWindow := user32.NewProc("ShowWindow")
	procBringWindowToTop := user32.NewProc("BringWindowToTop")
	procSetForegroundWindow := user32.NewProc("SetForegroundWindow")

	var target uintptr
	cb := syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		vis, _, _ := procIsWindowVisible.Call(hwnd)
		if vis == 0 {
			return 1
		}
		var clsBuf [128]uint16
		cn, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&clsBuf[0])), uintptr(len(clsBuf)))
		if cn == 0 || !isBrowserWindowClass(syscall.UTF16ToString(clsBuf[:cn])) {
			return 1
		}
		var buf [256]uint16
		n, _, _ := procGetWindowTextW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if n == 0 {
			return 1
		}
		title := syscall.UTF16ToString(buf[:n])
		if strings.Contains(title, titleSubstr) {
			target = hwnd
			return 0 // 停止枚举
		}
		return 1
	})
	_, _, _ = procEnumWindows.Call(cb, 0)
	if target == 0 {
		return false
	}
	if iconic, _, _ := procIsIconic.Call(target); iconic != 0 {
		_, _, _ = procShowWindow.Call(target, swRestore)
	}
	_, _, _ = procBringWindowToTop.Call(target)
	fg, _, _ := procSetForegroundWindow.Call(target)
	return fg != 0
}

// openDirectoryInExplorer 使用 Windows 资源管理器打开指定目录。
func openDirectoryInExplorer(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("解析目录路径失败: %w", err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return fmt.Errorf("创建日志目录失败: %w", err)
	}
	cmd := exec.Command("explorer.exe", abs)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("打开资源管理器失败: %w", err)
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
