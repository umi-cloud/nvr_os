//go:build unix

package items

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const pgidKillGrace = 5 * time.Second

// terminatePgid 按 SIGTERM -> grace -> SIGKILL 回收整个进程组（彻底避免孙进程泄漏），返回是否已回收完毕。
func terminatePgid(pid int, grace time.Duration, done <-chan struct{}) bool {
	if pid <= 0 {
		return true
	}
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	if grace <= 0 {
		grace = pgidKillGrace
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		select {
		case <-done:
			return true
		case <-time.After(2 * time.Second):
			return false
		}
	}
}

func runCmdWithPgidOpts(ctx context.Context, extraEnv []string, stdin string, hasStdin bool, name string, args ...string) (string, string, error) {
	if ctx.Err() != nil {
		return "", "", ctx.Err()
	}
	cmd := exec.Command(name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	if hasStdin {
		cmd.Stdin = strings.NewReader(stdin)
	}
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
		if terminatePgid(cmd.Process.Pid, pgidKillGrace, done) {
			return outBuf.String(), errBuf.String(), ctx.Err()
		}
		// 极端 D-state 僵死导致 cmd.Wait() 未返回时，不读 outBuf/errBuf 防止竞态
		return "", "", ctx.Err()
	}
}

func runCmdWithPgid(ctx context.Context, name string, args ...string) (string, string, error) {
	return runCmdWithPgidOpts(ctx, nil, "", false, name, args...)
}

func runCmdWithPgidAndEnv(ctx context.Context, extraEnv []string, name string, args ...string) (string, string, error) {
	return runCmdWithPgidOpts(ctx, extraEnv, "", false, name, args...)
}

func runCmdWithPgidAndStdin(ctx context.Context, stdin, name string, args ...string) (string, string, error) {
	return runCmdWithPgidOpts(ctx, nil, stdin, true, name, args...)
}

func isCharDev(info os.FileInfo) bool {
	return info.Mode()&os.ModeCharDevice != 0
}

func isBlockDev(info os.FileInfo) bool {
	return info.Mode()&os.ModeDevice != 0 && info.Mode()&os.ModeCharDevice == 0
}

// alignedBuf 分配 4096 字节对齐缓冲区供 O_DIRECT 读写。
func alignedBuf(size int) []byte {
	const align = 4096
	raw := make([]byte, size+align)
	offset := int(uintptr(unsafe.Pointer(&raw[0])) % align)
	if offset != 0 {
		offset = align - offset
	}
	return raw[offset : offset+size]
}

type readLoopResult struct {
	readTotal int64
	sum       [32]byte
	elapsed   time.Duration
	err       error
}

// directReadBytes 用 O_DIRECT 按单调时钟顺序读取指定 MB 数，返回 MB/s 与 SHA256。
// - strictDirect=true（eMMC SHA256 回读校验）严禁静默回退页缓存，O_DIRECT 返回 EINVAL 直接报错；
// - strictDirect=false（块设备顺序测速）仅在明确 EINVAL 时回退普通只读并调用 fadvise(DONTNEED)；
// - 读循环在独立 goroutine 执行，ctx 超时立即关闭 fd 并返回，防止坏盘触发 SCSI EH 长期阻塞并占锁；
// - 读不满目标字节（提前 EOF）一律返回明确错误，防止空盘/截断文件假通过。
func directReadBytes(ctx context.Context, path string, megabytes int, strictDirect bool) (mbps int, sum [32]byte, err error) {
	if megabytes <= 0 {
		megabytes = 32
	}
	if ctx.Err() != nil {
		return 0, sum, ctx.Err()
	}

	usedFallback := false
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECT, 0)
	if err != nil {
		if !errors.Is(err, syscall.EINVAL) {
			return 0, sum, err
		}
		if strictDirect {
			return 0, sum, fmt.Errorf("O_DIRECT unsupported on %s (%w); refusing buffered page-cache fallback", path, err)
		}
		f, err = os.Open(path)
		if err != nil {
			return 0, sum, err
		}
		usedFallback = true
		fadviseDontNeed(f.Fd())
	}

	target := int64(megabytes) << 20
	resCh := make(chan readLoopResult, 1)
	go func() {
		buf := alignedBuf(1 << 20)
		h := sha256.New()
		var readTotal int64
		start := time.Now() // Go time.Now() 内置单调时钟，不受墙上时钟校时影响

		for readTotal < target {
			if ctx.Err() != nil {
				resCh <- readLoopResult{readTotal: readTotal, err: ctx.Err()}
				return
			}
			want := int64(len(buf))
			if rem := target - readTotal; rem < want {
				want = rem
			}
			n, rerr := f.Read(buf[:want])
			if n > 0 {
				_, _ = h.Write(buf[:n])
				readTotal += int64(n)
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					break
				}
				resCh <- readLoopResult{readTotal: readTotal, err: rerr}
				return
			}
		}
		if usedFallback {
			fadviseDontNeed(f.Fd())
		}
		var digest [32]byte
		copy(digest[:], h.Sum(nil))
		resCh <- readLoopResult{
			readTotal: readTotal,
			sum:       digest,
			elapsed:   time.Since(start),
		}
	}()

	select {
	case <-ctx.Done():
		// 立即关闭 fd 唤醒或打断阻塞读，不阻塞调用方等待 SCSI EH
		_ = f.Close()
		return 0, sum, ctx.Err()
	case res := <-resCh:
		_ = f.Close()
		if res.err != nil {
			return 0, sum, res.err
		}
		if res.readTotal < target {
			return 0, sum, fmt.Errorf("short read from %s: got %d bytes, want %d bytes", path, res.readTotal, target)
		}
		elapsed := res.elapsed
		if elapsed <= 0 {
			elapsed = time.Millisecond
		}
		mb := float64(res.readTotal) / (1024 * 1024)
		return int(mb / elapsed.Seconds()), res.sum, nil
	}
}

// writeRandomSyncFile 用 O_SYNC 向指定路径写入指定 MB 随机数据并返回 SHA256。
func writeRandomSyncFile(ctx context.Context, path string, megabytes int) ([32]byte, error) {
	var sum [32]byte
	if megabytes <= 0 {
		megabytes = 32
	}
	urand, err := os.Open("/dev/urandom")
	if err != nil {
		return sum, fmt.Errorf("open /dev/urandom: %w", err)
	}
	defer func() { _ = urand.Close() }()

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|syscall.O_SYNC, 0o600)
	if err != nil {
		return sum, err
	}
	defer func() { _ = f.Close() }()

	buf := make([]byte, 1<<20)
	h := sha256.New()
	for i := 0; i < megabytes; i++ {
		if ctx.Err() != nil {
			return sum, ctx.Err()
		}
		if _, err := io.ReadFull(urand, buf); err != nil {
			return sum, err
		}
		if _, err := f.Write(buf); err != nil {
			return sum, err
		}
		_, _ = h.Write(buf)
	}
	if err := f.Sync(); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}
