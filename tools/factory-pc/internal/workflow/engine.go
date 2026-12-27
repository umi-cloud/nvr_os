package workflow

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"factory-pc/internal/agentclient"
	"factory-pc/internal/board"
	"factory-pc/internal/ledger"
	"factory-pc/internal/pki"
	"factory-pc/internal/proto"
)

// PKISigner 抽象平台直签接口，便于单测替换。
type PKISigner interface {
	FactorySign(ctx context.Context, csrJSON []byte, token string, macs []string) (pki.IssuedCertificate, error)
}

// BoardSnapshot 为 PC 通过 HTTP GET /api/v1/status 探测到的主板快照，供 Web 大屏渲染。
type BoardSnapshot struct {
	IP           string             `json:"ip"`
	Connected    bool               `json:"connected"`
	Profile      board.Profile      `json:"profile"`
	Capabilities proto.Capabilities `json:"capabilities"`
	BootID       string             `json:"boot_id,omitempty"`
	Stage        string             `json:"stage"`
	SN           string             `json:"sn"`
	MAC1         string             `json:"mac1,omitempty"`
	MAC2         string             `json:"mac2,omitempty"`
	BootNonce    string             `json:"boot_nonce"`
	Device       proto.DeviceInfo   `json:"device"`
	ClockSynced  bool               `json:"clock_synced"`
	ClockNote    string             `json:"clock_note,omitempty"`
	Result       board.TestSummary  `json:"result"`
	Aging        proto.AgingStatus  `json:"aging"`
	QC           proto.QCStatus     `json:"qc"`
	QCRequired   bool               `json:"qc_required"`
	QCFail       string             `json:"qc_fail,omitempty"`
	RecentLog    string             `json:"recent_log,omitempty"`
	CertVerified bool               `json:"cert_verified"`
	CertNote     string             `json:"cert_note,omitempty"`
	AgingScreen  string             `json:"aging_screen,omitempty"`
	AgingFail    string             `json:"aging_fail,omitempty"`
	AgingSummary string             `json:"aging_summary,omitempty"`
	Error        string             `json:"error,omitempty"`
	UpdatedAtUTC string             `json:"updated_at_utc"`
}

// ProvisionRequest 为 PCBA 写号发证请求。
type ProvisionRequest struct {
	SN       string `json:"sn"`
	MAC1     string `json:"mac1"`
	MAC2     string `json:"mac2"`
	Token    string `json:"-"` // 仅内存传入，禁止 JSON 序列化
	Operator string `json:"operator"`
}

// ProvisionResult 为写号发证结果。
type ProvisionResult struct {
	SN             string `json:"sn"`
	MAC1           string `json:"mac1"`
	MAC2           string `json:"mac2"`
	CertSN         string `json:"cert_sn"`
	CertExpiresAt  string `json:"cert_expires_at"`
	StageAfter     string `json:"stage_after"`
	SkippedWrite   bool   `json:"skipped_write"`
	LedgerFile     string `json:"ledger_file,omitempty"`
	LedgerError    string `json:"ledger_error,omitempty"`
	NeedsReconcile bool   `json:"needs_reconcile,omitempty"`
}

// FinishResult 为老化后出货收尾结果。
type FinishResult struct {
	LedgerFile       string `json:"ledger_file,omitempty"`
	LedgerError      string `json:"ledger_error,omitempty"`
	NeedsReconcile   bool   `json:"needs_reconcile,omitempty"`
	ReconcileMessage string `json:"reconcile_message,omitempty"`
}

// FinishRequest 为老化后出货收尾请求。
type FinishRequest struct {
	FinishAction string `json:"finish_action"` // none / poweroff / reboot
	QCConfirmed  bool   `json:"qc_confirmed"`  // capabilities.manual_qc_confirm=true 时必填
	Operator     string `json:"operator"`
}

// AgingResetRequest 为老化失败解锁重跑请求。
type AgingResetRequest struct {
	Reboot   bool   `json:"reboot"`
	Reason   string `json:"reason,omitempty"`
	Operator string `json:"operator,omitempty"`
}

// AgingResetResult 为老化失败解锁重跑结果。
type AgingResetResult struct {
	Stage          string `json:"stage"`
	Action         string `json:"action"`
	ClearedReason  string `json:"cleared_reason,omitempty"`
	LedgerFile     string `json:"ledger_file,omitempty"`
	LedgerError    string `json:"ledger_error,omitempty"`
	NeedsReconcile bool   `json:"needs_reconcile,omitempty"`
}

// Engine 实现方案 B（零 SSH 私钥）双 OS 统一产线工作流引擎（全量 capabilities 驱动）。
type Engine struct {
	Agent  agentclient.Agent
	PKI    PKISigner
	Ledger *ledger.Writer
	Now    func() time.Time
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now().UTC()
	}
	return time.Now().UTC()
}

// Inspect 调 GET /api/v1/status 获取主板状态，并在年份 < 2026 或偏差 > 60s 时主动调 POST /api/v1/sync-time。
func (e *Engine) Inspect(ctx context.Context, ip string) (BoardSnapshot, error) {
	st, err := e.Agent.Status(ctx, ip)
	if err != nil {
		snap := BoardSnapshot{
			IP:           ip,
			UpdatedAtUTC: e.now().Format(time.RFC3339),
			Error:        err.Error(),
		}
		return snap, err
	}
	return e.InspectWithStatus(ctx, ip, st), nil
}

// InspectWithStatus 直接复用探测阶段已获取的 StatusResponse 组装主板快照并执行必要的校时检查。
func (e *Engine) InspectWithStatus(ctx context.Context, ip string, st proto.StatusResponse) BoardSnapshot {
	snap := BoardSnapshot{
		IP:           ip,
		UpdatedAtUTC: e.now().Format(time.RFC3339),
		Connected:    true,
	}
	caps := st.Capabilities
	if caps.MACCount <= 0 {
		caps.MACCount = st.MACCount
	}
	if !caps.ManualQCConfirm && st.QCRequired {
		caps.ManualQCConfirm = true
	}
	snap.Capabilities = caps
	snap.BootID = st.BootID
	snap.Profile = board.ProfileFromCapabilities(st.Board, st.OSFamily, caps.MACCount, caps.SNPrefix)
	snap.Stage = st.Stage
	snap.SN = st.SN
	snap.MAC1 = st.MAC1
	snap.MAC2 = st.MAC2
	snap.BootNonce = st.BootNonce
	snap.Device = st.Device
	snap.Aging = st.Aging
	if snap.Aging.TempC == 0 && snap.Device.TempC > 0 && snap.Aging.Status != "" && snap.Aging.Status != "idle" {
		snap.Aging.TempC = snap.Device.TempC
	}
	snap.QC = st.QC
	snap.QCRequired = caps.ManualQCConfirm
	snap.QCFail = st.QCFail
	snap.RecentLog = st.RecentLog
	snap.CertVerified = st.CertVerified
	snap.CertNote = st.CertNote
	snap.AgingFail = st.AgingFail
	snap.AgingScreen = st.AgingScreen
	snap.AgingSummary = st.AgingSummary

	var failedItems []string
	for _, it := range st.Items {
		if !it.Pass && !it.Skip {
			failedItems = append(failedItems, it.Item)
		}
	}
	snap.Result = board.TestSummary{
		Board:    st.Board,
		Stage:    st.Stage,
		SN:       st.SN,
		Status:   st.Overall,
		FullPass: st.FullPass,
		Failed:   failedItems,
		Items:    st.Items,
	}

	if boardTime, perr := time.Parse(time.RFC3339, st.UTCTime); perr == nil {
		pcNow := e.now()
		diff := math.Abs(pcNow.Sub(boardTime).Seconds())
		if boardTime.Year() < 2026 || diff > 60 {
			syncResp, serr := e.Agent.SyncTime(ctx, ip, proto.SyncTimeRequest{
				BootNonce:  st.BootNonce,
				UTCRFC3339: pcNow.Format(time.RFC3339),
			})
			if serr == nil && syncResp.Synced {
				snap.ClockSynced = true
				snap.ClockNote = fmt.Sprintf("已校时为 %s", syncResp.UTCTime)
			} else if serr != nil {
				snap.ClockNote = "校时失败：" + serr.Error()
			}
		} else {
			snap.ClockNote = fmt.Sprintf("时间正常（偏差 %.0fs）", diff)
		}
	}

	return snap
}

// ProvisionAndSign 执行方案 B 的 PCBA 原子写号发证流。
func (e *Engine) ProvisionAndSign(ctx context.Context, snap BoardSnapshot, req ProvisionRequest) (ProvisionResult, error) {
	req.SN = strings.ToUpper(strings.TrimSpace(req.SN))
	req.MAC1 = strings.ToLower(strings.TrimSpace(req.MAC1))
	req.MAC2 = strings.ToLower(strings.TrimSpace(req.MAC2))

	res := ProvisionResult{
		SN:         req.SN,
		MAC1:       req.MAC1,
		MAC2:       req.MAC2,
		StageAfter: snap.Stage,
	}
	failRecord := func(err error) (ProvisionResult, error) {
		_, _ = e.appendLedger(ledger.Record{
			Station:      "pcba",
			Board:        snap.Profile.Board,
			OSFamily:     snap.Profile.OSFamily,
			DeviceSN:     req.SN,
			MAC1:         req.MAC1,
			MAC2:         req.MAC2,
			StageBefore:  stageLabel(snap.Stage),
			StageAfter:   stageLabel(res.StageAfter),
			PCBASummary:  FormatPCBASummary(snap.Result),
			Result:       "FAIL",
			ErrorMessage: err.Error(),
			Operator:     req.Operator,
		}, req.Token)
		return res, err
	}

	if snap.Stage != "" && snap.Stage != "pcba" {
		return failRecord(fmt.Errorf("当前主板阶段为 %s，不允许执行 PCBA 写号", snap.Stage))
	}
	if err := board.ValidateIdentity(snap.Profile, req.SN, req.MAC1, req.MAC2); err != nil {
		return failRecord(err)
	}
	if strings.TrimSpace(req.Token) == "" {
		return failRecord(errors.New("未设置产测令牌（factory_token），请先在顶部输入当批令牌"))
	}
	if e.PKI == nil {
		return failRecord(errors.New("未初始化 PKI 签发客户端"))
	}
	if e.Ledger != nil {
		if err := e.Ledger.CheckWritable(); err != nil {
			return res, err
		}
	}

	alreadyWrittenSameSN := snap.Stage == "pcba" && strings.EqualFold(snap.SN, req.SN)
	if !alreadyWrittenSameSN && !snap.Result.FullPass {
		return failRecord(errors.New("主板尚未通过全部单项测试（full PASS），禁止写号"))
	}

	provResp, err := e.Agent.ProvisionCSR(ctx, snap.IP, proto.ProvisionCSRRequest{
		BootNonce:     snap.BootNonce,
		ExpectedStage: snap.Stage,
		SN:            req.SN,
		MAC1:          req.MAC1,
		MAC2:          req.MAC2,
	})
	if err != nil {
		return failRecord(fmt.Errorf("主板写号/生密失败: %w", err))
	}
	res.SkippedWrite = !provResp.Provisioned
	res.StageAfter = "pcba"

	var macs []string
	if req.MAC1 != "" {
		macs = append(macs, req.MAC1)
	}
	if req.MAC2 != "" {
		macs = append(macs, req.MAC2)
	}
	issued, err := e.PKI.FactorySign(ctx, provResp.CSR, req.Token, macs)
	if err != nil {
		return failRecord(err)
	}
	res.CertSN = issued.CertificateSN
	res.CertExpiresAt = issued.ExpiresAtUTC()

	instResp, err := e.Agent.CertInstall(ctx, snap.IP, proto.CertInstallRequest{
		BootNonce:      snap.BootNonce,
		ExpectedStage:  "pcba",
		SN:             req.SN,
		CertificatePEM: issued.CertificatePEM,
		CAChainPEM:     issued.CAChainPEM,
	})
	if err != nil {
		return failRecord(fmt.Errorf("主板灌入/验签证书失败: %w", err))
	}
	res.StageAfter = instResp.Stage

	var lerr error
	res.LedgerFile, lerr = e.appendLedger(ledger.Record{
		Station:       "pcba",
		Board:         snap.Profile.Board,
		OSFamily:      snap.Profile.OSFamily,
		DeviceSN:      req.SN,
		MAC1:          req.MAC1,
		MAC2:          req.MAC2,
		CertSN:        res.CertSN,
		CertExpiresAt: res.CertExpiresAt,
		StageBefore:   stageLabel(snap.Stage),
		StageAfter:    res.StageAfter,
		PCBASummary:   FormatPCBASummary(snap.Result),
		Result:        "PASS",
		Operator:      req.Operator,
	}, req.Token)
	if lerr != nil {
		res.LedgerError = lerr.Error()
		res.NeedsReconcile = true
	}

	return res, nil
}

// ResignPCBA 针对已处于 pcba-pass 但缺少有效证书的板子执行幂等补签（传入板端 MAC 列表）。
func (e *Engine) ResignPCBA(ctx context.Context, snap BoardSnapshot, token, operator string) (ProvisionResult, error) {
	mac1, mac2 := snapshotMACs(snap)
	res := ProvisionResult{SN: snap.SN, MAC1: mac1, MAC2: mac2, StageAfter: snap.Stage}
	if snap.Stage != "pcba-pass" {
		return res, fmt.Errorf("当前阶段为 %s，补签仅适用于 pcba-pass", stageLabel(snap.Stage))
	}
	if strings.TrimSpace(snap.SN) == "" {
		return res, errors.New("未读取到主板 SN，无法补签")
	}
	if strings.TrimSpace(token) == "" {
		return res, errors.New("未设置产测令牌（factory_token）")
	}
	if e.Ledger != nil {
		if err := e.Ledger.CheckWritable(); err != nil {
			return res, err
		}
	}

	provResp, err := e.Agent.ProvisionCSR(ctx, snap.IP, proto.ProvisionCSRRequest{
		BootNonce:     snap.BootNonce,
		ExpectedStage: "pcba-pass",
		SN:            snap.SN,
		MAC1:          mac1,
		MAC2:          mac2,
	})
	if err != nil {
		_, _ = e.appendLedger(ledger.Record{
			Station: "pcba-resign", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
			DeviceSN: snap.SN, MAC1: mac1, MAC2: mac2, StageBefore: "pcba-pass", StageAfter: "pcba-pass",
			Result: "FAIL", ErrorMessage: err.Error(), Operator: operator,
		}, token)
		return res, err
	}

	var macs []string
	if mac1 != "" {
		macs = append(macs, mac1)
	}
	if mac2 != "" {
		macs = append(macs, mac2)
	}
	issued, err := e.PKI.FactorySign(ctx, provResp.CSR, token, macs)
	if err != nil {
		_, _ = e.appendLedger(ledger.Record{
			Station: "pcba-resign", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
			DeviceSN: snap.SN, MAC1: mac1, MAC2: mac2, StageBefore: "pcba-pass", StageAfter: "pcba-pass",
			Result: "FAIL", ErrorMessage: err.Error(), Operator: operator,
		}, token)
		return res, err
	}
	res.CertSN = issued.CertificateSN
	res.CertExpiresAt = issued.ExpiresAtUTC()

	if _, err := e.Agent.CertInstall(ctx, snap.IP, proto.CertInstallRequest{
		BootNonce:      snap.BootNonce,
		ExpectedStage:  "pcba-pass",
		SN:             snap.SN,
		CertificatePEM: issued.CertificatePEM,
		CAChainPEM:     issued.CAChainPEM,
	}); err != nil {
		_, _ = e.appendLedger(ledger.Record{
			Station: "pcba-resign", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
			DeviceSN: snap.SN, MAC1: mac1, MAC2: mac2, StageBefore: "pcba-pass", StageAfter: "pcba-pass",
			Result: "FAIL", ErrorMessage: err.Error(), Operator: operator,
		}, token)
		return res, err
	}

	var lerr error
	res.LedgerFile, lerr = e.appendLedger(ledger.Record{
		Station: "pcba-resign", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
		DeviceSN: snap.SN, MAC1: mac1, MAC2: mac2, CertSN: res.CertSN, CertExpiresAt: res.CertExpiresAt,
		StageBefore: "pcba-pass", StageAfter: "pcba-pass", Result: "PASS", Operator: operator,
	}, token)
	if lerr != nil {
		res.LedgerError = lerr.Error()
		res.NeedsReconcile = true
	}
	return res, nil
}

// RunQC 触发板端后台重测整机快检（POST /api/v1/qc/run）。
func (e *Engine) RunQC(ctx context.Context, snap BoardSnapshot) (proto.QCRunResponse, error) {
	if snap.Stage != "aging-pass" {
		return proto.QCRunResponse{}, fmt.Errorf("当前阶段为 %s，整机快检仅允许在 aging-pass 执行", stageLabel(snap.Stage))
	}
	return e.Agent.RunQC(ctx, snap.IP, proto.QCRunRequest{
		BootNonce:     snap.BootNonce,
		ExpectedStage: "aging-pass",
	})
}

// ResetAging 解锁老化失败主板并可选重启重跑（POST /api/v1/aging/reset），同时写入当日台账留痕。
func (e *Engine) ResetAging(ctx context.Context, snap BoardSnapshot, req AgingResetRequest) (AgingResetResult, error) {
	var out AgingResetResult
	if snap.Stage != "pcba-pass" {
		return out, fmt.Errorf("当前阶段为 %s，解锁重跑老化仅允许在 pcba-pass 老化失败态执行", stageLabel(snap.Stage))
	}
	if snap.Aging.Status == "running" {
		return out, errors.New("主板老化正在正常运行中，禁止解锁重跑")
	}
	isFailed := snap.Aging.Status == "fail" || strings.TrimSpace(snap.AgingFail) != ""
	if !isFailed {
		return out, errors.New("主板当前不处于老化失败状态，无需解锁重跑")
	}
	if e.Ledger != nil {
		if err := e.Ledger.CheckWritable(); err != nil {
			return out, err
		}
	}

	mac1, mac2 := snapshotMACs(snap)
	note := strings.TrimSpace(req.Reason)
	resp, err := e.Agent.ResetAging(ctx, snap.IP, proto.AgingResetRequest{
		BootNonce:     snap.BootNonce,
		ExpectedStage: "pcba-pass",
		Reboot:        req.Reboot,
		Reason:        note,
	})
	if err != nil {
		var apiErr *agentclient.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			friendlyErr := errors.New("板端 factory-agent 版本较旧，不支持远程解锁；请在板端执行 `factory-ctl stage set pcba-pass && reboot`（更新板端镜像后即可一键解锁）")
			_, _ = e.appendLedger(ledger.Record{
				Station: "aging_reset", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
				DeviceSN: snap.SN, MAC1: mac1, MAC2: mac2, StageBefore: "pcba-pass", StageAfter: "pcba-pass",
				AgingMinutes: snap.Aging.ElapsedS / 60, AgingMaxTempC: snap.Aging.MaxTempC,
				Result: "FAIL", ErrorMessage: friendlyErr.Error(), Operator: req.Operator,
			})
			return out, friendlyErr
		}
		_, _ = e.appendLedger(ledger.Record{
			Station: "aging_reset", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
			DeviceSN: snap.SN, MAC1: mac1, MAC2: mac2, StageBefore: "pcba-pass", StageAfter: "pcba-pass",
			AgingMinutes: snap.Aging.ElapsedS / 60, AgingMaxTempC: snap.Aging.MaxTempC,
			Result: "FAIL", ErrorMessage: err.Error(), Operator: req.Operator,
		})
		return out, fmt.Errorf("解锁重跑老化失败: %w", err)
	}

	clearedReason := strings.TrimSpace(resp.ClearedReason)
	if clearedReason == "" {
		clearedReason = strings.TrimSpace(snap.Aging.FailReason)
	}
	if clearedReason == "" {
		clearedReason = strings.TrimSpace(strings.Split(snap.AgingFail, "\n")[0])
	}
	summaryParts := []string{"action=aging_reset"}
	if clearedReason != "" {
		summaryParts = append(summaryParts, "cleared_reason="+clearedReason)
	}
	if note != "" {
		summaryParts = append(summaryParts, "note="+note)
	}

	out.Stage = resp.Stage
	if out.Stage == "" {
		out.Stage = "pcba-pass"
	}
	out.Action = resp.Action
	out.ClearedReason = clearedReason

	f, lerr := e.appendLedger(ledger.Record{
		Station:       "aging_reset",
		Board:         snap.Profile.Board,
		OSFamily:      snap.Profile.OSFamily,
		DeviceSN:      snap.SN,
		MAC1:          mac1,
		MAC2:          mac2,
		StageBefore:   "pcba-pass",
		StageAfter:    out.Stage,
		PCBASummary:   strings.Join(summaryParts, " | "),
		AgingMinutes:  snap.Aging.ElapsedS / 60,
		AgingMaxTempC: snap.Aging.MaxTempC,
		Result:        "PASS",
		Operator:      req.Operator,
	})
	out.LedgerFile = f
	if lerr != nil {
		out.LedgerError = lerr.Error()
		out.NeedsReconcile = true
	}
	return out, nil
}

// Finish 执行老化后出货收尾（POST /api/v1/finish：aging-pass -> shipped），全量由 capabilities 驱动。
func (e *Engine) Finish(ctx context.Context, snap BoardSnapshot, req FinishRequest) (FinishResult, error) {
	var out FinishResult
	if snap.Stage != "aging-pass" {
		return out, fmt.Errorf("当前阶段为 %s，出货收尾仅允许在 aging-pass 执行", stageLabel(snap.Stage))
	}
	if snap.QC.State == "running" {
		return out, errors.New("板端整机快检正在执行中，请等待通过后再出货收尾")
	}
	if !snap.QC.Passed || !snap.QC.SNMatch || (snap.BootID != "" && !snap.QC.BootMatch) {
		if snap.BootID != "" && !snap.QC.BootMatch && (snap.QC.State == "pass" || snap.QC.UpdatedAt != "") {
			return out, errors.New("板端快检通过记录不属于本轮开机（boot_id 不匹配），禁止出货收尾，请点击「重测快检」")
		}
		if !snap.QC.SNMatch && (snap.QC.State == "pass" || snap.QC.UpdatedAt != "") {
			return out, errors.New("板端快检通过记录与当前设备 SN 不匹配，禁止出货收尾，请点击「重测快检」")
		}
		return out, errors.New("板端整机快检未通过（qc.passed=false），禁止出货收尾，请等待快检通过或点击「重测快检」")
	}
	if snap.Capabilities.ManualQCConfirm && !req.QCConfirmed {
		return out, errors.New("当前板型出货前必须先勾选确认已完成整机感官复检")
	}
	if e.Ledger != nil {
		if err := e.Ledger.CheckWritable(); err != nil {
			return out, err
		}
	}
	action := strings.TrimSpace(req.FinishAction)
	if action == "" {
		action = "none"
	}
	mac1, mac2 := snapshotMACs(snap)
	if _, err := e.Agent.Finish(ctx, snap.IP, proto.FinishRequest{
		BootNonce:     snap.BootNonce,
		ExpectedStage: "aging-pass",
		Action:        action,
		QCConfirmed:   req.QCConfirmed,
	}); err != nil {
		// Finish 返回错误时（如板端已收尾断电导致回执中断），立即复查一次板端状态避免台账错记 FAIL
		checkCtx, cancelCheck := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		checkSt, checkErr := e.Agent.Status(checkCtx, snap.IP)
		cancelCheck()

		confirmedShipped := checkErr == nil && checkSt.Stage == "shipped"
		if !confirmedShipped && checkErr != nil {
			var apiErr *agentclient.APIError
			if errors.As(checkErr, &apiErr) && (apiErr.StatusCode == http.StatusForbidden || apiErr.Code == "shipped") {
				confirmedShipped = true
			}
		}

		if confirmedShipped {
			note := "出货回执中断后复查确认板端已出货（原错误：" + err.Error() + "）"
			f, lerr := e.appendLedger(ledger.Record{
				Station: "finish", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
				DeviceSN: snap.SN, MAC1: mac1, MAC2: mac2, StageBefore: "aging-pass", StageAfter: "shipped",
				AgingMinutes: snap.Aging.ElapsedS / 60, AgingMaxTempC: snap.Aging.MaxTempC,
				Result: "PASS", ErrorMessage: note, Operator: req.Operator,
			})
			out.LedgerFile = f
			out.ReconcileMessage = note
			if lerr != nil {
				out.LedgerError = lerr.Error()
				out.NeedsReconcile = true
			}
			return out, nil
		}

		if checkErr == nil && checkSt.Stage == "aging-pass" {
			_, _ = e.appendLedger(ledger.Record{
				Station: "finish", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
				DeviceSN: snap.SN, MAC1: mac1, MAC2: mac2, StageBefore: "aging-pass", StageAfter: "aging-pass",
				Result: "FAIL", ErrorMessage: err.Error(), Operator: req.Operator,
			})
			return out, fmt.Errorf("出货收尾失败: %w", err)
		}

		// 复查仍连不上或返回非预期状态：记为 NEEDS_RECONCILE（待核对），不误记为未出货 FAIL
		checkDetail := "未知状态"
		if checkErr != nil {
			checkDetail = checkErr.Error()
		} else {
			checkDetail = "stage=" + stageLabel(checkSt.Stage)
		}
		reconcileMsg := fmt.Sprintf("出货回执中断且复查无法确认板端状态，已记为待核对，请人工确认是否已出货（finish=%v；复查=%s）", err, checkDetail)
		f, lerr := e.appendLedger(ledger.Record{
			Station: "finish", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
			DeviceSN: snap.SN, MAC1: mac1, MAC2: mac2, StageBefore: "aging-pass", StageAfter: "unknown",
			AgingMinutes: snap.Aging.ElapsedS / 60, AgingMaxTempC: snap.Aging.MaxTempC,
			Result: "NEEDS_RECONCILE", ErrorMessage: reconcileMsg, Operator: req.Operator,
		})
		out.LedgerFile = f
		out.NeedsReconcile = true
		out.ReconcileMessage = reconcileMsg
		if lerr != nil {
			out.LedgerError = lerr.Error()
		}
		return out, errors.New(reconcileMsg)
	}
	f, lerr := e.appendLedger(ledger.Record{
		Station: "finish", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
		DeviceSN: snap.SN, MAC1: mac1, MAC2: mac2, StageBefore: "aging-pass", StageAfter: "shipped",
		AgingMinutes: snap.Aging.ElapsedS / 60, AgingMaxTempC: snap.Aging.MaxTempC,
		Result: "PASS", Operator: req.Operator,
	})
	out.LedgerFile = f
	if lerr != nil {
		out.LedgerError = lerr.Error()
		out.NeedsReconcile = true
	}
	return out, nil
}

// SnapshotMACs 从主板快照提取 MAC1/MAC2（优先厂商区写号字段，缺失时回退网卡实时 MAC）。
func SnapshotMACs(snap BoardSnapshot) (string, string) {
	return snapshotMACs(snap)
}

func snapshotMACs(snap BoardSnapshot) (string, string) {
	m1 := strings.ToLower(strings.TrimSpace(snap.MAC1))
	m2 := strings.ToLower(strings.TrimSpace(snap.MAC2))
	var detected []string
	appendUnique := func(mac string) {
		mac = strings.ToLower(strings.TrimSpace(mac))
		if mac == "" || mac == "00:00:00:00:00:00" {
			return
		}
		for _, cur := range detected {
			if cur == mac {
				return
			}
		}
		detected = append(detected, mac)
	}
	for _, n := range snap.Device.NICLinks {
		if n.Name == "end0" || n.Name == "eth0" {
			appendUnique(n.MAC)
		}
	}
	for _, n := range snap.Device.NICLinks {
		appendUnique(n.MAC)
	}
	for _, entry := range snap.Device.MACs {
		if idx := strings.Index(entry, "="); idx >= 0 {
			appendUnique(entry[idx+1:])
		} else {
			appendUnique(entry)
		}
	}
	for _, mac := range detected {
		if m1 == "" {
			m1 = mac
			continue
		}
		if m2 == "" && mac != m1 {
			m2 = mac
		}
	}
	if snap.Profile.MACCount == 1 {
		m2 = ""
	}
	return m1, m2
}

// FormatPCBASummary 生成精简的 PCBA 汇总串供 CSV 台账记录。
func FormatPCBASummary(res board.TestSummary) string {
	if len(res.Items) == 0 {
		return res.Status
	}
	passed := 0
	var failed []string
	for _, it := range res.Items {
		if it.Pass && !it.Skip {
			passed++
		} else if !it.Pass && !it.Skip {
			failed = append(failed, it.Item)
		}
	}
	if len(failed) > 0 {
		return fmt.Sprintf("FAIL(%d/%d):%s", passed, len(res.Items), strings.Join(failed, ";"))
	}
	return fmt.Sprintf("%d/%d PASS", passed, len(res.Items))
}

// FormatReportText 生成面向现场排障与归档的单板纯文本报告（绝不含任何令牌）。
func FormatReportText(snap BoardSnapshot) string {
	var b strings.Builder
	fmt.Fprintf(&b, "=== UMI 单板产测与老化报告 ===\n")
	fmt.Fprintf(&b, "时间(UTC): %s\n", snap.UpdatedAtUTC)
	fmt.Fprintf(&b, "IP: %s | 板型: %s (%s) | 阶段: %s | SN: %s\n",
		snap.IP, snap.Profile.Board, snap.Profile.OSFamily, stageLabel(snap.Stage), snap.SN)
	fmt.Fprintf(&b, "固件: %s | 槽位: %s | 内核: %s | 内存: %d MB | 温度: %d C | 运行: %d s\n",
		snap.Device.FWVersion, snap.Device.Slot, snap.Device.Kernel, snap.Device.MemTotalMB, snap.Device.TempC, snap.Device.UptimeS)
	if len(snap.Device.MACs) > 0 {
		fmt.Fprintf(&b, "网口 MAC: %s\n", strings.Join(snap.Device.MACs, ", "))
	}
	fmt.Fprintf(&b, "\n--- PCBA 单项测试 (%s) ---\n", FormatPCBASummary(snap.Result))
	for _, it := range snap.Result.Items {
		st := "OK"
		if it.Skip {
			st = "SKIP"
		} else if !it.Pass {
			st = "FAIL"
		}
		fmt.Fprintf(&b, "  %-4s %-10s %3ds  %s\n", st, it.Item, it.Sec, it.Msg)
	}
	fmt.Fprintf(&b, "\n--- 老化遥测与结论 ---\n")
	fmt.Fprintf(&b, "状态: %s | 时长: %d/%d min | 温度: 当前 %d C / 峰值 %d C / 红线 %d C\n",
		snap.Aging.Status, snap.Aging.ElapsedS/60, snap.Aging.TargetS/60,
		snap.Aging.TempC, snap.Aging.MaxTempC, snap.Aging.LimitTempC)
	for _, l := range snap.Aging.Loads {
		fmt.Fprintf(&b, "  负载 %-6s status=%-7s rounds=%d %s\n", l.Name, l.Status, l.Rounds, l.Message)
	}
	if snap.Aging.FailReason != "" {
		fmt.Fprintf(&b, "老化失败原因: %s\n", snap.Aging.FailReason)
	}
	if snap.QC.State != "" || len(snap.QC.Items) > 0 || snap.QC.Passed {
		fmt.Fprintf(&b, "\n--- 整机快检（QC） ---\n")
		fmt.Fprintf(&b, "状态: %s | passed=%v | sn_match=%v | boot_match=%v | updated_at=%s\n",
			snap.QC.State, snap.QC.Passed, snap.QC.SNMatch, snap.QC.BootMatch, snap.QC.UpdatedAt)
		for _, it := range snap.QC.Items {
			fmt.Fprintf(&b, "  %-7s %-10s %s\n", it.Status, it.Name, it.Detail)
		}
	}
	if snap.QCFail != "" {
		fmt.Fprintf(&b, "\n--- QC 失败记录 ---\n%s\n", snap.QCFail)
	}
	if snap.RecentLog != "" {
		fmt.Fprintf(&b, "\n--- 最近产测日志 ---\n%s\n", snap.RecentLog)
	}
	return b.String()
}

func (e *Engine) appendLedger(rec ledger.Record, secretTokens ...string) (string, error) {
	if e.Ledger == nil {
		return "", nil
	}
	return e.Ledger.Append(rec, secretTokens...)
}

func stageLabel(s string) string {
	if s == "" {
		return "<empty>"
	}
	return s
}
