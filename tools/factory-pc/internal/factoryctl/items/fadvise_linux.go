//go:build linux

package items

import "syscall"

// fadviseDontNeed 提示内核释放对应文件页缓存（POSIX_FADV_DONTNEED = 4）。
func fadviseDontNeed(fd uintptr) {
	const posixFadvDontNeed = 4
	_, _, _ = syscall.Syscall6(syscall.SYS_FADVISE64, fd, 0, 0, posixFadvDontNeed, 0, 0)
}
