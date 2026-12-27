package factoryctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"factory-pc/internal/factoryctl/items"
	"factory-pc/internal/proto"
)

type qcReportDoc struct {
	SchemaVersion int            `json:"schema_version"`
	Board         string         `json:"board"`
	SN            string         `json:"sn"`
	State         string         `json:"state"`
	ElapsedMs     int64          `json:"elapsed_ms"`
	UpdatedAt     string         `json:"updated_at"`
	Items         []proto.QCItem `json:"items"`
}

// RunQC 执行整机组装快检（支持 builtin_items 与 external_qc 两种模式）：
// - 持 qc.lock（冲突返 ErrLockBusy 退出码 11 且绝不覆写 qc.json）；
// - 强校验 stage == aging-pass 后立即清除旧 qc-pass.json 与 .factory-ctl-qc-fail.json；
// - 通过写 tmpfs /run/factory-ctl/qc-pass.json（含 status:"PASS", sn, boot_id, ts）；
// - 失败写简明 /userdata/.factory-ctl-qc-fail.json。
func (c *Controller) RunQC(ctx context.Context, doFinish bool) error {
	if c.Cfg == nil {
		return &ExitError{Code: ExitUsage, Msg: "board config not loaded"}
	}
	if c.Vendor == nil || !c.Vendor.Ready() {
		return fmt.Errorf("vendor storage not ready")
	}

	lock, err := AcquireLock(c.Paths.QCLockFile())
	if err != nil {
		// 拿锁冲突时直接返回 ExitLockBusy，绝不触碰或覆写进行中的 qc.json
		return err
	}

	released := false
	releaseLock := func() {
		if !released {
			released = true
			lock.Release()
		}
	}
	defer releaseLock()

	info, err := c.Vendor.ReadInfo(ctx)
	if err != nil {
		return err
	}
	if info.Stage != "aging-pass" {
		return fmt.Errorf("stage is %q, qc requires aging-pass", info.Stage)
	}
	sn := info.SN
	bootID := c.ReadBootID()

	// 持锁启动即清除旧凭证与失败记录，彻底防止旧 PASS 逃逸或旧 FAIL 残留
	_ = os.Remove(c.Paths.QCPassFile())
	_ = os.Remove(c.Paths.QCFailFile())
	_ = os.Remove(filepath.Join(c.Paths.UserdataDir, ".factory-ctl-qc-pass"))
	_ = os.Remove(filepath.Join(c.Paths.UserdataDir, ".factory-ctl-qc-fail"))

	c.setLED("busy", false)
	t0 := time.Now()

	var runErr error
	var failedItems []string
	var timedOut bool

	switch c.Cfg.QC.Mode {
	case "external_qc":
		failedItems, timedOut, runErr = c.runExternalQC(ctx, sn)
	default:
		failedItems, timedOut, runErr = c.runBuiltinQC(ctx, sn, t0)
	}

	if runErr != nil {
		_ = os.Remove(c.Paths.QCPassFile())
		reason := runErr.Error()
		if len(failedItems) > 0 {
			reason = fmt.Sprintf("failed items: %s (%s)", strings.Join(failedItems, ", "), reason)
		}
		if c.isMounted(c.Paths.UserdataDir) {
			failDoc := proto.QCFailDoc{
				TS:          c.now().UTC().Format(time.RFC3339),
				Reason:      truncateStr(reason, 256),
				FailedItems: failedItems,
			}
			if raw, merr := json.Marshal(failDoc); merr == nil {
				_ = AtomicWriteFile(c.Paths.QCFailFile(), append(raw, '\n'), 0o644)
			}
		}
		c.setLED("fail", false)
		if timedOut {
			return &ExitError{Code: ExitTimeout, Msg: reason}
		}
		return &ExitError{Code: ExitFail, Msg: reason}
	}

	// 写入 tmpfs 本轮通过凭证（绑定 boot_id + sn，断电重启自动清空）
	passDoc := proto.QCPassDoc{
		Status: "PASS",
		SN:     sn,
		BootID: bootID,
		TS:     c.now().UTC().Format(time.RFC3339),
	}
	passRaw, err := json.Marshal(passDoc)
	if err != nil {
		return err
	}
	if err := AtomicWriteFile(c.Paths.QCPassFile(), append(passRaw, '\n'), 0o644); err != nil {
		return fmt.Errorf("write %s: %w", c.Paths.QCPassFile(), err)
	}
	_ = os.Remove(c.Paths.QCFailFile())
	c.setLED("finish_wait", false)

	// 释放 qc.lock 后才允许可选的 auto_finish 进入 finish.lock -> qc.lock
	releaseLock()

	if !doFinish || !c.Cfg.Capabilities.AutoFinish || c.pcAttachedExists() {
		return nil
	}
	return c.waitIPAndAutoFinish(ctx)
}

func (c *Controller) runBuiltinQC(ctx context.Context, sn string, t0 time.Time) (failedItems []string, timedOut bool, err error) {
	itemNames := c.Cfg.QC.Items
	if len(itemNames) == 0 {
		itemNames = []string{"sata", "eth", "usbeth", "usb", "rtc", "thermal", "cert"}
	}
	itemTimeout := time.Duration(c.Cfg.QC.ItemTimeoutSec) * time.Second
	if itemTimeout <= 0 {
		itemTimeout = 20 * time.Second
	}

	qcItems := make([]proto.QCItem, len(itemNames))
	for i, name := range itemNames {
		qcItems[i] = proto.QCItem{Name: name, Status: "pending"}
	}
	writeRep := func(state string) error {
		doc := qcReportDoc{
			SchemaVersion: 1,
			Board:         c.Cfg.Board,
			SN:            sn,
			State:         state,
			ElapsedMs:     time.Since(t0).Milliseconds(),
			UpdatedAt:     c.now().UTC().Format(time.RFC3339),
			Items:         qcItems,
		}
		raw, merr := json.Marshal(doc)
		if merr != nil {
			return merr
		}
		return AtomicWriteFile(c.Paths.QCReportFile(), append(raw, '\n'), 0o644)
	}
	if err := writeRep("running"); err != nil {
		return nil, false, err
	}

	env := c.itemEnv()
	for i, name := range itemNames {
		if ctx.Err() != nil {
			_ = writeRep("timeout")
			return failedItems, true, fmt.Errorf("qc interrupted/timed out")
		}
		if c.Cfg.IsSkipped(name) {
			qcItems[i] = proto.QCItem{Name: name, Status: "skip", Detail: "skipped by skip_items"}
			_ = writeRep("running")
			continue
		}
		itCtx, cancel := context.WithTimeout(ctx, itemTimeout)
		res := env.RunQCItem(itCtx, name, sn)
		itTimedOut := errors.Is(itCtx.Err(), context.DeadlineExceeded)
		cancel()

		if itTimedOut {
			detail := fmt.Sprintf("timeout after %ds", int(itemTimeout.Seconds()))
			if strings.TrimSpace(res.Msg) != "" {
				detail = fmt.Sprintf("%s (%s)", detail, strings.TrimSpace(res.Msg))
			}
			qcItems[i] = proto.QCItem{Name: name, Status: "fail", Detail: detail}
			failedItems = append(failedItems, name)
		} else if res.Skip {
			qcItems[i] = proto.QCItem{Name: name, Status: "skip", Detail: res.Msg}
		} else if res.Pass {
			qcItems[i] = proto.QCItem{Name: name, Status: "pass", Detail: res.Msg}
		} else {
			qcItems[i] = proto.QCItem{Name: name, Status: "fail", Detail: res.Msg}
			failedItems = append(failedItems, name)
		}
		_ = writeRep("running")
	}

	if len(failedItems) > 0 {
		_ = writeRep("fail")
		return failedItems, false, fmt.Errorf("qc failed: %s", strings.Join(failedItems, ", "))
	}
	if err := writeRep("pass"); err != nil {
		return nil, false, err
	}
	return nil, false, nil
}

func (c *Controller) runExternalQC(ctx context.Context, sn string) (failedItems []string, timedOut bool, err error) {
	if c.Cfg.Hardware.IPCQC == nil || strings.TrimSpace(c.Cfg.Hardware.IPCQC.Bin) == "" {
		return nil, false, fmt.Errorf("hardware.ipc_qc.bin is not configured")
	}
	spec := *toItemsIPCQC(*c.Cfg.Hardware.IPCQC)
	args := items.BuildIPCQCArgs(spec, "all", sn, c.Cfg.Board, c.Paths.QCReportFile())

	timeoutSec := c.Cfg.Capabilities.QCTimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = c.Cfg.QC.ItemTimeoutSec
	}
	if timeoutSec <= 0 {
		timeoutSec = 330
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	// 先落盘 running 占位，避免外部进程初始化慢时前端误判未启动
	initDoc := qcReportDoc{
		SchemaVersion: 1,
		Board:         c.Cfg.Board,
		SN:            sn,
		State:         "running",
		UpdatedAt:     c.now().UTC().Format(time.RFC3339),
		Items:         []proto.QCItem{},
	}
	if raw, merr := json.Marshal(initDoc); merr == nil {
		_ = AtomicWriteFile(c.Paths.QCReportFile(), append(raw, '\n'), 0o644)
	}

	binPath := c.Paths.InRoot(c.Cfg.Hardware.IPCQC.Bin)
	out, serr, rerr := c.runner().Run(runCtx, binPath, args...)
	isTO := errors.Is(runCtx.Err(), context.DeadlineExceeded)
	if !isTO && rerr != nil {
		var exitErr *exec.ExitError
		if errors.As(rerr, &exitErr) && exitErr.ExitCode() == ExitTimeout {
			isTO = true
		}
	}

	// 读取外部插件写出的 qc.json 汇总失败项
	var rep qcReportDoc
	if raw, err := os.ReadFile(c.Paths.QCReportFile()); err == nil {
		_ = json.Unmarshal(raw, &rep)
		for _, it := range rep.Items {
			if strings.EqualFold(it.Status, "fail") {
				failedItems = append(failedItems, it.Name)
			}
		}
	}
	if !isTO && strings.EqualFold(rep.State, "timeout") {
		isTO = true
	}

	if isTO {
		rep.SchemaVersion = 1
		rep.Board = c.Cfg.Board
		rep.SN = sn
		rep.State = "timeout"
		rep.UpdatedAt = c.now().UTC().Format(time.RFC3339)
		if raw, merr := json.Marshal(rep); merr == nil {
			_ = AtomicWriteFile(c.Paths.QCReportFile(), append(raw, '\n'), 0o644)
		}
		return failedItems, true, fmt.Errorf("external factory-qc timeout after %ds", timeoutSec)
	}
	if rerr != nil {
		if rep.State == "" || rep.State == "running" {
			rep.SchemaVersion = 1
			rep.Board = c.Cfg.Board
			rep.SN = sn
			rep.State = "fail"
			rep.UpdatedAt = c.now().UTC().Format(time.RFC3339)
			if raw, merr := json.Marshal(rep); merr == nil {
				_ = AtomicWriteFile(c.Paths.QCReportFile(), append(raw, '\n'), 0o644)
			}
		}
		return failedItems, false, fmt.Errorf("factory-qc failed: %s", firstNonEmptyStr(serr, out, rerr.Error()))
	}
	if !strings.EqualFold(rep.State, "pass") {
		return failedItems, false, fmt.Errorf("factory-qc exited 0 but qc.json state=%q (expected pass)", rep.State)
	}
	return nil, false, nil
}

func (c *Controller) pcAttachedExists() bool {
	_, err := os.Stat(c.Paths.PCAttachedFile())
	return err == nil
}

func (c *Controller) waitIPAndAutoFinish(ctx context.Context) error {
	waitIP := c.Cfg.Hardware.EthPrimary.DHCPWaitSec
	if waitIP <= 0 {
		waitIP = 60
	}
	for i := 0; i < waitIP; i++ {
		if c.pcAttachedExists() {
			return nil
		}
		if c.hasGlobalIPv4(ctx) {
			break
		}
		if err := c.sleep(ctx, time.Second); err != nil {
			return err
		}
	}
	if c.pcAttachedExists() {
		return nil
	}
	waitSec := c.Cfg.Capabilities.AutoFinishWaitSec
	if waitSec <= 0 {
		waitSec = 20
	}
	for i := 0; i < waitSec; i++ {
		if c.pcAttachedExists() {
			return nil
		}
		if err := c.sleep(ctx, time.Second); err != nil {
			return err
		}
	}
	if c.pcAttachedExists() {
		return nil
	}
	err := c.Finish(ctx, FinishOptions{
		Action:          "reboot",
		CheckPCAttached: true,
	})
	if errors.Is(err, ErrPCAttached) {
		return nil
	}
	return err
}

func truncateStr(s string, maxLen int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}
