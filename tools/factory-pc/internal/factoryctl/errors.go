package factoryctl

import (
	"errors"
	"fmt"
)

const (
	ExitOK       = 0
	ExitFail     = 1
	ExitUsage    = 2
	ExitLockBusy = 11
	ExitTimeout  = 124
	ExitSigInt   = 130
	ExitSigTerm  = 143
)

// ErrLockBusy 表示产测互斥锁已被其他进程或任务占用（对应退出码 11 / HTTP 409）。
var ErrLockBusy = errors.New("lock busy")

// ErrPCAttached 表示自动收尾持锁后复查发现 PC 已接入，需让权给 PC 放行。
var ErrPCAttached = errors.New("pc attached")

// ExitError 携带标准 CLI 退出码的结构化错误。
type ExitError struct {
	Code int
	Msg  string
	Err  error
}

func (e *ExitError) Error() string {
	if e.Msg != "" && e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Msg, e.Err)
	}
	if e.Msg != "" {
		return e.Msg
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("exit %d", e.Code)
}

func (e *ExitError) Unwrap() error { return e.Err }

// ExitCode 从错误中提取约定退出码。
func ExitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	if errors.Is(err, ErrLockBusy) {
		return ExitLockBusy
	}
	var ee *ExitError
	if errors.As(err, &ee) && ee.Code != 0 {
		return ee.Code
	}
	return ExitFail
}
