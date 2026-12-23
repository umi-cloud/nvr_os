package main

import (
	"context"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// minStandaloneWindowLifetime 用于区分“用户正常关闭独立窗口”与“浏览器瞬退/转交既有实例”。
// 小于该时长退出时不关闭本地服务，自动回退到系统默认浏览器，避免误杀服务。
const minStandaloneWindowLifetime = 2 * time.Second

// buildAppWindowArgs 构造 Edge/Chrome 独立应用窗口参数：
// 使用独立临时 profile 目录，保证进程生命周期与当前窗口绑定且不受个人扩展/缓存干扰。
func buildAppWindowArgs(url, profileDir string) []string {
	args := []string{
		"--app=" + url,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-extensions",
		"--disable-sync",
		"--disable-background-mode",
		// 最大化启动，固定尺寸在 768 高的屏上会伸出屏幕；window-size 只作还原后的大小
		"--start-maximized",
		"--window-size=1280,720",
	}
	if profileDir != "" {
		args = append(args, "--user-data-dir="+profileDir)
	}
	return args
}

// findAppBrowser 按优先级查找可用的 Chromium 系浏览器（Edge 优先，其次 Chrome）。
func findAppBrowser(candidates []string, statFn func(string) (os.FileInfo, error), lookPathFn func(string) (string, error)) string {
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if fi, err := statFn(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	for _, name := range appBrowserCommandNames() {
		if p, err := lookPathFn(name); err == nil && p != "" {
			return p
		}
	}
	return ""
}

const (
	uiProfilePrefix = "factory-pc-ui-"
	staleProfileAge = 24 * time.Hour
)

// cleanupStaleUIProfiles 清理异常断电或强杀后残留在临时目录超过 maxAge 的旧独立窗口配置目录。
func cleanupStaleUIProfiles(tempDir string, maxAge time.Duration, now time.Time) {
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		return
	}
	cutoff := now.Add(-maxAge)
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), uiProfilePrefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = os.RemoveAll(filepath.Join(tempDir, entry.Name()))
		}
	}
}

// launchUI 优先以 Edge/Chrome 独立应用窗口（--app=）打开大屏；
// 返回的 cleanup 函数须在主程序退出前调用，用于确定性终止残留窗口子进程并清理临时目录。
func launchUI(ctx context.Context, url string, onWindowClosed func()) func() {
	cleanupStaleUIProfiles(os.TempDir(), staleProfileAge, time.Now())

	browser := findAppBrowser(appBrowserCandidates(), os.Stat, exec.LookPath)
	if browser == "" {
		log.Printf("未检测到 Edge/Chrome，回退系统默认浏览器打开 %s", url)
		openDefaultBrowser(url)
		return func() {}
	}

	profileDir, err := os.MkdirTemp("", uiProfilePrefix+"*")
	if err != nil {
		log.Printf("创建独立窗口临时目录失败（%v），回退系统默认浏览器", err)
		openDefaultBrowser(url)
		return func() {}
	}

	cmd := exec.Command(browser, buildAppWindowArgs(url, profileDir)...)
	started := time.Now()
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(profileDir)
		log.Printf("启动独立窗口失败（%v），回退系统默认浏览器", err)
		openDefaultBrowser(url)
		return func() {}
	}
	log.Printf("已启动独立桌面窗口：%s（%s）", url, browser)

	browserDone := make(chan struct{})
	go func() {
		waitErr := cmd.Wait()
		_ = os.RemoveAll(profileDir)
		close(browserDone)
		if ctx.Err() != nil {
			return
		}
		elapsed := time.Since(started)
		if shouldShutdownAfterWindowExit(elapsed, waitErr) {
			log.Printf("独立桌面窗口已关闭（运行 %s，err=%v），正在退出产测工装", elapsed.Round(time.Millisecond), waitErr)
			if onWindowClosed != nil {
				onWindowClosed()
			}
			return
		}
		log.Printf("独立窗口启动后过快退出（%s, err=%v），保持后台服务并回退默认浏览器", elapsed.Round(time.Millisecond), waitErr)
		openDefaultBrowser(url)
	}()

	return func() {
		select {
		case <-browserDone:
			return
		default:
		}
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case <-browserDone:
		case <-time.After(1 * time.Second):
			_ = os.RemoveAll(profileDir)
		}
	}
}

func shouldShutdownAfterWindowExit(elapsed time.Duration, _ error) bool {
	// Windows Edge/Chrome 关闭独立窗口时经常返回非 0 退出码；
	// 只要运行满 2 秒即说明已正常打开并由用户关闭，均应触发主程序退出。
	return elapsed >= minStandaloneWindowLifetime
}
