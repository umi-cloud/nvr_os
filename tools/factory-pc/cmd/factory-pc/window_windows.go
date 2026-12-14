//go:build windows

package main

import (
	"log"
	"os"
	"os/exec"
	"path/filepath"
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
	if err := exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start(); err != nil {
		log.Printf("打开默认浏览器失败: %v", err)
	}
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
