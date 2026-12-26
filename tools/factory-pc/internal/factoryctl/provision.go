package factoryctl

import (
	"context"
	"fmt"
	"os"
	"strings"

	"factory-pc/internal/board"
)

// ProvisionOptions 控制写号行为。
type ProvisionOptions struct {
	DeferPass bool
	SN        string
	MAC1      string
	MAC2      string
}

// ProvisionResult 记录本次写号结果。
type ProvisionResult struct {
	Provisioned bool   `json:"provisioned"`
	Stage       string `json:"stage"`
	SN          string `json:"sn"`
	MAC1        string `json:"mac1"`
	MAC2        string `json:"mac2,omitempty"`
}

// Provision 执行受控写号：
// - 强校验 SN、mac_count 与 sn_prefix；
// - 若主板已存在 curSN 则强校同 SN + MAC（防覆写与防半截写入逃逸）；
// - require_cert: true 时绝不在无证书下擅自推进 pcba-pass。
func (c *Controller) Provision(ctx context.Context, opts ProvisionOptions) (ProvisionResult, error) {
	if c.Cfg == nil {
		return ProvisionResult{}, &ExitError{Code: ExitUsage, Msg: "board config not loaded"}
	}
	if c.Vendor == nil || !c.Vendor.Ready() {
		return ProvisionResult{}, fmt.Errorf("vendor storage not ready")
	}
	lock, err := AcquireLock(c.Paths.ProvisionLockFile())
	if err != nil {
		return ProvisionResult{}, err
	}
	defer lock.Release()

	sn := strings.ToUpper(strings.TrimSpace(opts.SN))
	mac1 := strings.ToLower(strings.TrimSpace(opts.MAC1))
	mac2 := strings.ToLower(strings.TrimSpace(opts.MAC2))

	prof := c.Profile()
	if err := board.ValidateIdentity(prof, sn, mac1, mac2); err != nil {
		return ProvisionResult{}, &ExitError{Code: ExitUsage, Msg: err.Error()}
	}

	info, err := c.Vendor.ReadInfo(ctx)
	if err != nil {
		return ProvisionResult{}, err
	}
	switch info.Stage {
	case "pcba-pass", "aging-pass", "shipped":
		return ProvisionResult{}, fmt.Errorf("already provisioned (stage=%s); refusing to overwrite", info.Stage)
	case "":
		if info.SN != "" {
			return ProvisionResult{}, fmt.Errorf("legacy pre-provisioned board (stage is empty but SN=%s exists); refusing to overwrite", info.SN)
		}
	case "pcba":
	default:
		return ProvisionResult{}, fmt.Errorf("invalid stage %q for provision", info.Stage)
	}

	// 若主板已写入 SN（如上次断网续办）：强校同 SN + 全部 MAC，绝不覆写
	if info.SN != "" {
		if !strings.EqualFold(info.SN, sn) {
			return ProvisionResult{}, fmt.Errorf("board already has SN=%s; refusing to overwrite with SN=%s", info.SN, sn)
		}
		if info.MAC1 == "" || info.MAC1 != mac1 {
			return ProvisionResult{}, fmt.Errorf("board already has MAC1=%q, does not match %q", info.MAC1, mac1)
		}
		if prof.MACCount >= 2 && (info.MAC2 == "" || info.MAC2 != mac2) {
			return ProvisionResult{}, fmt.Errorf("board already has MAC2=%q, does not match %q", info.MAC2, mac2)
		}
		if !opts.DeferPass && c.Cfg.Capabilities.RequireCert {
			if _, verr := c.CertVerify(ctx, sn); verr != nil {
				return ProvisionResult{}, fmt.Errorf("require_cert=true: refusing to advance stage=pcba-pass without valid device certificate (%v); use --defer-pass for PC signing", verr)
			}
			if err := c.Vendor.WriteStage(ctx, "pcba-pass"); err != nil {
				return ProvisionResult{}, err
			}
			return ProvisionResult{Provisioned: false, Stage: "pcba-pass", SN: sn, MAC1: mac1, MAC2: mac2}, nil
		}
		if !opts.DeferPass && !c.Cfg.Capabilities.RequireCert {
			if err := c.Vendor.WriteStage(ctx, "pcba-pass"); err != nil {
				return ProvisionResult{}, err
			}
			return ProvisionResult{Provisioned: false, Stage: "pcba-pass", SN: sn, MAC1: mac1, MAC2: mac2}, nil
		}
		return ProvisionResult{Provisioned: false, Stage: "pcba", SN: sn, MAC1: mac1, MAC2: mac2}, nil
	}

	// 首次写号必须已通过本轮完整 PCBA 测试（full PASS，无跳过项）
	summary := c.ReadSummary()
	if !summary.FullPass {
		return ProvisionResult{}, fmt.Errorf("no full PASS in this boot (status=%q full_pass=%v); refusing to provision", summary.Status, summary.FullPass)
	}
	if !opts.DeferPass && c.Cfg.Capabilities.RequireCert {
		return ProvisionResult{}, fmt.Errorf("require_cert=true: refusing to advance stage=pcba-pass without certificate; pass --defer-pass and install signed cert before advancing")
	}

	// 首次写 SN 前先写 stage=pcba 并回读，防止中途断电落入“空阶段 + 非空 SN”锁死态
	if info.Stage == "" {
		if err := c.Vendor.WriteStage(ctx, "pcba"); err != nil {
			return ProvisionResult{}, err
		}
	}

	if err := c.Vendor.WriteIdentity(ctx, sn, mac1, mac2); err != nil {
		return ProvisionResult{}, err
	}

	// 双网口 NVR 写完 MAC 后立即刷新 USB 网口 .link（若工具存在）
	if prof.MACCount >= 2 {
		usbMacBin := c.USBETHMacBin
		if usbMacBin == "" {
			usbMacBin = c.Paths.InRoot("/usr/local/sbin/usb-eth-mac")
		}
		if st, serr := os.Stat(usbMacBin); serr == nil && !st.IsDir() {
			if _, stderr, rerr := c.runner().Run(ctx, usbMacBin); rerr != nil {
				return ProvisionResult{}, fmt.Errorf("usb-eth-mac failed (SN/MAC already written): %w (%s)", rerr, strings.TrimSpace(stderr))
			}
		}
	}

	nextStage := "pcba"
	if !opts.DeferPass {
		// 仅当 require_cert=false 时允许直接推进 pcba-pass
		if err := c.Vendor.WriteStage(ctx, "pcba-pass"); err != nil {
			return ProvisionResult{}, err
		}
		nextStage = "pcba-pass"
	}
	_ = c.writeSummary(nextStage, sn, "PROVISIONED", false, nil)
	return ProvisionResult{
		Provisioned: true,
		Stage:       nextStage,
		SN:          sn,
		MAC1:        mac1,
		MAC2:        mac2,
	}, nil
}
