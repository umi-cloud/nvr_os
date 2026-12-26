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
	"syscall"
	"time"
	"unsafe"
)

func configureCmdPgid(cmd *exec.Cmd) {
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

func runCmdWithPgid(ctx context.Context, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	configureCmdPgid(cmd)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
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

// directReadBytes 用 O_DIRECT（不支持时回退普通读）按单调时钟顺序读取指定 MB 数，返回 MB/s 与 SHA256。
func directReadBytes(ctx context.Context, path string, megabytes int) (mbps int, sum [32]byte, err error) {
	if megabytes <= 0 {
		megabytes = 32
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECT, 0)
	if err != nil {
		// tmpfs 或特殊文件系统不支持 O_DIRECT 时回退常规只读
		f, err = os.Open(path)
		if err != nil {
			return 0, sum, err
		}
	}
	defer func() { _ = f.Close() }()

	buf := alignedBuf(1 << 20)
	h := sha256.New()
	target := int64(megabytes) << 20
	var readTotal int64
	start := time.Now() // Go time.Now() 内置单调时钟，不受墙上时钟校时影响

	for readTotal < target {
		if ctx.Err() != nil {
			return 0, sum, ctx.Err()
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
			return 0, sum, rerr
		}
	}
	if readTotal == 0 {
		return 0, sum, fmt.Errorf("read 0 bytes from %s", path)
	}
	elapsed := time.Since(start)
	if elapsed <= 0 {
		elapsed = time.Millisecond
	}
	mb := float64(readTotal) / (1024 * 1024)
	speed := int(mb / elapsed.Seconds())
	copy(sum[:], h.Sum(nil))
	return speed, sum, nil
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
