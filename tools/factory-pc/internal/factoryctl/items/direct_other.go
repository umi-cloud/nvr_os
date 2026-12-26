//go:build !unix

package items

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

func runCmdWithPgid(ctx context.Context, name string, args ...string) (string, string, error) {
	return runCmdWithPgidAndEnv(ctx, nil, name, args...)
}

func runCmdWithPgidAndEnv(ctx context.Context, extraEnv []string, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(extraEnv) > 0 {
		cmd.Env = append(os.Environ(), extraEnv...)
	}
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func runCmdWithPgidAndStdin(ctx context.Context, stdin, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func isCharDev(info os.FileInfo) bool  { return info.Mode()&os.ModeCharDevice != 0 }
func isBlockDev(info os.FileInfo) bool { return info.Mode()&os.ModeDevice != 0 }

func directReadBytes(ctx context.Context, path string, megabytes int, _ bool) (int, [32]byte, error) {
	var sum [32]byte
	if megabytes <= 0 {
		megabytes = 32
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, sum, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	target := int64(megabytes) << 20
	start := time.Now()
	n, err := io.CopyN(h, f, target)
	if err != nil && err != io.EOF {
		return 0, sum, err
	}
	if n < target {
		return 0, sum, fmt.Errorf("short read from %s: got %d bytes, want %d bytes", path, n, target)
	}
	el := time.Since(start)
	if el <= 0 {
		el = time.Millisecond
	}
	copy(sum[:], h.Sum(nil))
	return int((float64(n) / (1024 * 1024)) / el.Seconds()), sum, nil
}

func writeRandomSyncFile(ctx context.Context, path string, megabytes int) ([32]byte, error) {
	var sum [32]byte
	f, err := os.Create(path)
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
		if _, err := rand.Read(buf); err != nil {
			return sum, err
		}
		if _, err := f.Write(buf); err != nil {
			return sum, err
		}
		_, _ = h.Write(buf)
	}
	_ = f.Sync()
	copy(sum[:], h.Sum(nil))
	return sum, nil
}
