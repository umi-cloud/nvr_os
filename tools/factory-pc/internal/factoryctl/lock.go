package factoryctl

import (
	"fmt"
	"os"
	"path/filepath"
)

// FileLock 封装基于原生 syscall.Flock 的非阻塞互斥文件锁。
type FileLock struct {
	path string
	f    *os.File
}

// AcquireLock 非阻塞获取指定路径的排他文件锁；已被占用时返回 ErrLockBusy（退出码 11）。
func AcquireLock(path string) (*FileLock, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir lock dir: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock %s: %w", path, err)
	}
	if err := flockExclusiveNB(f); err != nil {
		_ = f.Close()
		if err == ErrLockBusy {
			return nil, fmt.Errorf("%w: %s", ErrLockBusy, filepath.Base(path))
		}
		return nil, fmt.Errorf("flock %s: %w", path, err)
	}
	return &FileLock{path: path, f: f}, nil
}

// Release 释放文件锁并关闭描述符。
func (l *FileLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = flockUnlock(l.f)
	_ = l.f.Close()
	l.f = nil
}

// LockSet 按全系统固定锁序持有多把锁，释放时逆序归还。
type LockSet struct {
	locks []*FileLock
}

// AcquireFinishLocks 按固定锁序 finish.lock -> qc.lock 获取出货双锁，任一冲突立即释放已持锁并返回 ErrLockBusy。
func AcquireFinishLocks(paths Paths) (*LockSet, error) {
	finLock, err := AcquireLock(paths.FinishLockFile())
	if err != nil {
		return nil, err
	}
	qcLock, err := AcquireLock(paths.QCLockFile())
	if err != nil {
		finLock.Release()
		return nil, err
	}
	return &LockSet{locks: []*FileLock{finLock, qcLock}}, nil
}

// Release 逆序释放全部已持有文件锁。
func (ls *LockSet) Release() {
	if ls == nil {
		return
	}
	for i := len(ls.locks) - 1; i >= 0; i-- {
		ls.locks[i].Release()
	}
	ls.locks = nil
}

// AtomicWriteFile 同目录临时文件 -> 写盘 -> fsync -> 原子重命名 -> fsync 父目录。
func AtomicWriteFile(dst string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dst)+".tmp.*")
	if err != nil {
		return fmt.Errorf("create temp for %s: %w", dst, err)
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write %s: %w", dst, err)
	}
	if err := tmp.Chmod(perm); err != nil {
		cleanup()
		return fmt.Errorf("chmod %s: %w", dst, err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync %s: %w", dst, err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close %s: %w", dst, err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename %s: %w", dst, err)
	}
	_ = FsyncPath(dir)
	return nil
}
