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
	"time"
)

func configureCmdPgid(_ *exec.Cmd) {}

func runCmdWithPgid(ctx context.Context, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

func isCharDev(info os.FileInfo) bool  { return info.Mode()&os.ModeCharDevice != 0 }
func isBlockDev(info os.FileInfo) bool { return info.Mode()&os.ModeDevice != 0 }

func directReadBytes(ctx context.Context, path string, megabytes int) (int, [32]byte, error) {
	var sum [32]byte
	f, err := os.Open(path)
	if err != nil {
		return 0, sum, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	start := time.Now()
	n, err := io.CopyN(h, f, int64(megabytes)<<20)
	if err != nil && err != io.EOF {
		return 0, sum, err
	}
	if n == 0 {
		return 0, sum, fmt.Errorf("read 0 bytes from %s", path)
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
