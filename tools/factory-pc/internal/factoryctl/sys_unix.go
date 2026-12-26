//go:build unix

package factoryctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func flockExclusiveNB(f *os.File) error {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return ErrLockBusy
		}
		return err
	}
	return nil
}

func flockUnlock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// SyncFS 触发内核全局文件系统同步。
func SyncFS() {
	syscall.Sync()
}

// FsyncPath 对指定文件、目录或块设备调用原生 syscall.Fsync（绕过 BusyBox sync 缺陷）。
func FsyncPath(path string) error {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open %s for fsync: %w", path, err)
	}
	defer func() { _ = syscall.Close(fd) }()
	if err := syscall.Fsync(fd); err != nil {
		return fmt.Errorf("fsync %s: %w", path, err)
	}
	return nil
}

func isReadOnlyFSError(err error) bool {
	return errors.Is(err, syscall.EROFS)
}

// RunCommandWithPgid 在独立进程组内执行命令；ctx 超时或取消时通过 TerminateProcessGroup (SIGTERM -> 5s -> SIGKILL) 杀净整个进程组。
func RunCommandWithPgid(ctx context.Context, name string, args ...string) (string, string, error) {
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	if err := cmd.Start(); err != nil {
		return "", "", err
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
		return outBuf.String(), errBuf.String(), waitErr
	case <-ctx.Done():
		if TerminateProcessGroup(cmd.Process.Pid, 5*time.Second, done) {
			return outBuf.String(), errBuf.String(), ctx.Err()
		}
		// 极端 D-state 僵死导致 cmd.Wait() 仍未退出时，禁止触碰 outBuf/errBuf 防止数据竞态
		return "", "", ctx.Err()
	}
}

// ConfigureProcessGroup 为子进程启用独立进程组，确保超时或取消时可整组回收。
func ConfigureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 5 * time.Second
	cmd.Cancel = func() error {
		if cmd.Process == nil || cmd.Process.Pid <= 0 {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
}

// TerminateProcessGroup 按 SIGTERM -> grace -> SIGKILL 顺序强杀整个进程组，返回进程是否已完全退出回收。
func TerminateProcessGroup(pid int, grace time.Duration, done <-chan struct{}) bool {
	if pid <= 0 {
		return true
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	if grace <= 0 {
		grace = 5 * time.Second
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		if done == nil {
			return false
		}
		select {
		case <-done:
			return true
		case <-time.After(2 * time.Second):
			return false
		}
	}
}

func killProcess(pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func isCharDevice(info os.FileInfo) bool {
	return info.Mode()&os.ModeCharDevice != 0
}
