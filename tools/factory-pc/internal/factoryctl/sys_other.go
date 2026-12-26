//go:build !unix

package factoryctl

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"syscall"
	"time"
)

func flockExclusiveNB(_ *os.File) error { return nil }
func flockUnlock(_ *os.File) error      { return nil }
func SyncFS()                           {}
func FsyncPath(_ string) error          { return nil }
func isReadOnlyFSError(_ error) bool    { return false }
func ConfigureProcessGroup(_ *exec.Cmd) {}
func TerminateProcessGroup(_ int, _ time.Duration, _ <-chan struct{}) bool {
	return true
}
func killProcess(_ int, _ syscall.Signal) error { return nil }
func processAlive(_ int) bool                   { return false }
func isCharDevice(info os.FileInfo) bool        { return info.Mode()&os.ModeCharDevice != 0 }

func RunCommandWithPgid(ctx context.Context, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}
