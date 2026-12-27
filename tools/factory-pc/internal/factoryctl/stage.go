package factoryctl

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// GetStage 读取厂商区 stage / sn / mac1 / mac2。
func (c *Controller) GetStage(ctx context.Context) (VendorInfo, error) {
	if c.Vendor == nil || !c.Vendor.Ready() {
		return VendorInfo{}, fmt.Errorf("vendor storage not ready")
	}
	return c.Vendor.ReadInfo(ctx)
}

// SetStage 切换产测阶段（受控返修入口）：
// 严格顺序：先写 vendor_storage + 原生 fsync + 回读校验成功，再清旧持久化证据与 /run/factory-ctl/* 缓存。
func (c *Controller) SetStage(ctx context.Context, stage string) error {
	stage = strings.TrimSpace(stage)
	switch stage {
	case "pcba", "pcba-pass", "aging-pass", "shipped":
	default:
		return &ExitError{Code: ExitUsage, Msg: fmt.Sprintf("invalid stage %q (allowed: pcba|pcba-pass|aging-pass|shipped)", stage)}
	}
	if c.Vendor == nil || !c.Vendor.Ready() {
		return fmt.Errorf("vendor storage not ready")
	}
	// 1. 先持久化写入 vendor_storage + fsync + 回读确认
	if err := c.Vendor.WriteStage(ctx, stage); err != nil {
		return err
	}
	// 2. 仅在写 stage 成功后，清除历史老化/QC 证据与 /run/factory-ctl 缓存
	userdataResiduals := []string{
		c.Paths.AgingResultFile(),
		c.Paths.AgingFailFile(),
		c.Paths.AgingCheckpointFile(),
		c.Paths.AgingShortRebootsFile(),
		c.Paths.QCFailFile(),
		filepath.Join(c.Paths.UserdataDir, ".factory-ctl-aging-fail"),
		filepath.Join(c.Paths.UserdataDir, ".factory-ctl-aging-fail.screen"),
		filepath.Join(c.Paths.UserdataDir, ".factory-ctl-qc-pass"),
		filepath.Join(c.Paths.UserdataDir, ".factory-ctl-qc-fail"),
	}
	for _, p := range userdataResiduals {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove persisted aging/qc state %s: %w", p, err)
		}
	}
	runCaches := []string{
		c.Paths.QCReportFile(),
		c.Paths.QCPassFile(),
		c.Paths.AgingProgressFile(),
		c.Paths.AgingRunJSONFile(),
		c.Paths.ResultsFile(),
		c.Paths.SummaryFile(),
		c.Paths.ScreenFile(),
		filepath.Join(c.Paths.RunDir, "aging"),
	}
	for _, p := range runCaches {
		_ = os.RemoveAll(p)
	}
	SyncFS()
	_ = FsyncPath(c.Paths.UserdataDir)
	return nil
}

// FormatStageInfo 生成标准多行输出。
func FormatStageInfo(info VendorInfo) string {
	val := func(s string) string {
		if strings.TrimSpace(s) == "" {
			return "<empty>"
		}
		return s
	}
	return fmt.Sprintf("stage: %s\nsn   : %s\nmac1 : %s\nmac2 : %s\n",
		val(info.Stage), val(info.SN), val(info.MAC1), val(info.MAC2))
}
