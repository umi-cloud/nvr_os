//go:build linux

package items

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDirectReadShortEOFTimeoutAndPgidGrandchildCleanup(t *testing.T) {
	dir := t.TempDir()

	// 1. P1-4：提前 EOF 短读必须明确报错
	shortFile := filepath.Join(dir, "short.bin")
	_ = os.WriteFile(shortFile, make([]byte, 4096), 0o600)
	if _, _, err := directReadBytes(context.Background(), shortFile, 1, false); err == nil || !strings.Contains(err.Error(), "short read") {
		t.Fatalf("expected short read error, got: %v", err)
	}

	// 2. P1-4：阻塞读在 ctx 超时时立即返回（用命名 FIFO 模拟无写入阻塞，验证不卡死）
	fifoPath := filepath.Join(dir, "block.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	// 打开只写端避免 open(O_RDONLY) 阻塞，保持无数据写入使 Read 阻塞
	wfd, err := os.OpenFile(fifoPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = wfd.Close() }()
	toCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	_, _, rerr := directReadBytes(toCtx, fifoPath, 1, false)
	if rerr == nil {
		t.Fatal("expected timeout error on blocked FIFO read")
	}
	if time.Since(t0) > 2*time.Second {
		t.Fatalf("blocked directReadBytes did not abort promptly on ctx cancel: %v", time.Since(t0))
	}

	// 3. P1-8：runCmdWithPgid 取消后连同后台孙进程一并杀净
	pidFile := filepath.Join(dir, "grandchild.pid")
	cmdCtx, cmdCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cmdCancel()
	_, _, _ = runCmdWithPgid(cmdCtx, "/bin/sh", "-c", "sleep 60 & echo $! > "+pidFile+"; wait")
	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("grandchild pid file not written: %v", err)
	}
	gcPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || gcPID <= 1 {
		t.Fatalf("invalid grandchild pid: %q", string(rawPID))
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(gcPID, 0); err != nil {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	_ = syscall.Kill(gcPID, syscall.SIGKILL)
	t.Fatalf("grandchild pid %d survived process-group teardown", gcPID)
}

func TestWatchdogSysfsPresentAndMissingWithProcFDFallback(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "dev"), 0o755)
	// 用 /dev/null 软链在无 root 单测中构造真实字符设备节点
	if err := os.Symlink("/dev/null", filepath.Join(root, "dev", "watchdog0")); err != nil {
		t.Fatal(err)
	}
	sysfsDir := filepath.Join(root, "sys", "class", "watchdog", "watchdog0")
	_ = os.MkdirAll(sysfsDir, 0o755)
	stateFile := filepath.Join(sysfsDir, "state")

	env := &Env{
		Spec: Spec{
			Watchdog: &WatchdogSpec{
				SysfsState:   "/sys/class/watchdog/watchdog0/state",
				ExpectActive: true,
			},
		},
		RootDir: root,
	}

	// 1. sysfs state 存在且为 active -> PASS；为 inactive -> FAIL
	_ = os.WriteFile(stateFile, []byte("active\n"), 0o644)
	if r := env.RunPCBAItem(context.Background(), "watchdog"); !r.Pass {
		t.Fatalf("watchdog with sysfs state=active expected PASS, got: %+v", r)
	}
	_ = os.WriteFile(stateFile, []byte("inactive\n"), 0o644)
	if r := env.RunPCBAItem(context.Background(), "watchdog"); r.Pass {
		t.Fatalf("watchdog with sysfs state=inactive expected FAIL, got: %+v", r)
	}

	// 2. CONFIG_WATCHDOG_SYSFS 关闭（state 文件 ENOENT）且无任何进程持有 fd -> FAIL
	_ = os.Remove(stateFile)
	_ = os.MkdirAll(filepath.Join(root, "proc", "1", "fd"), 0o755)
	if r := env.RunPCBAItem(context.Background(), "watchdog"); r.Pass {
		t.Fatalf("watchdog without sysfs state and without fd holder must FAIL: %+v", r)
	}

	// 3. CONFIG_WATCHDOG_SYSFS 关闭，但 PID 1 真实持有 /proc/1/fd/9 -> /dev/watchdog0 -> PASS
	if err := os.Symlink("/dev/watchdog0", filepath.Join(root, "proc", "1", "fd", "9")); err != nil {
		t.Fatal(err)
	}
	if r := env.RunPCBAItem(context.Background(), "watchdog"); !r.Pass || !strings.Contains(r.Msg, "pid 1") {
		t.Fatalf("watchdog held by pid 1 fd expected PASS, got: %+v", r)
	}
}
