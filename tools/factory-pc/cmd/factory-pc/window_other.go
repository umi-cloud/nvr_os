//go:build !windows

package main

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

func appBrowserCandidates() []string {
	if runtime.GOOS == "darwin" {
		return []string{
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		}
	}
	return nil
}

func appBrowserCommandNames() []string {
	return []string{"microsoft-edge", "google-chrome", "chromium", "chromium-browser"}
}

func openDefaultBrowser(url string) {
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		cmd = exec.Command("open", url)
	} else {
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err != nil {
		log.Printf("打开默认浏览器失败: %v", err)
		return
	}
	go func() { _ = cmd.Wait() }()
}

func showErrorDialog(title, message string) {
	log.Printf("[ERROR] %s: %s", title, message)
}

func showInfoDialog(title, message string) {
	log.Printf("[INFO] %s: %s", title, message)
}

func focusExistingWindow(_ string) bool {
	return false
}

func openDirectoryInExplorer(dir string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("解析目录路径失败: %w", err)
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return fmt.Errorf("创建日志目录失败: %w", err)
	}
	var cmd *exec.Cmd
	if runtime.GOOS == "darwin" {
		cmd = exec.Command("open", abs)
	} else {
		cmd = exec.Command("xdg-open", abs)
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
