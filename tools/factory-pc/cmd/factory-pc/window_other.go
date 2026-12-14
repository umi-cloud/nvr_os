//go:build !windows

package main

import (
	"log"
	"os/exec"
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
	}
}

func showErrorDialog(title, message string) {
	log.Printf("[ERROR] %s: %s", title, message)
}

func showInfoDialog(title, message string) {
	log.Printf("[INFO] %s: %s", title, message)
}
