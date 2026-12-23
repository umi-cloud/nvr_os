package workflow

import (
	"context"
	"errors"
	"fmt"
	"math"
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
	IP           string            `json:"ip"`
	Connected    bool              `json:"connected"`
	Profile      board.Profile     `json:"profile"`
	Stage        string            `json:"stage"`
	SN           string            `json:"sn"`
	BootNonce    string            `json:"boot_nonce"`
	Device       proto.DeviceInfo  `json:"device"`
	ClockSynced  bool              `json:"clock_synced"`
	ClockNote    string            `json:"clock_note,omitempty"`
	Result       board.TestSummary `json:"result"`
	Aging        proto.AgingStatus `json:"aging"`
	QCFail       string            `json:"qc_fail,omitempty"`
	RecentLog    string            `json:"recent_log,omitempty"`
	CertVerified bool              `json:"cert_verified"`
	CertNote     string            `json:"cert_note,omitempty"`
	AgingScreen  string            `json:"aging_screen,omitempty"`
	AgingFail    string            `json:"aging_fail,omitempty"`
	AgingSummary string            `json:"aging_summary,omitempty"`
	Error        string            `json:"error,omitempty"`
	UpdatedAtUTC string            `json:"updated_at_utc"`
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
	LedgerFile     string `json:"ledger_file,omitempty"`
	LedgerError    string `json:"ledger_error,omitempty"`
	NeedsReconcile bool   `json:"needs_reconcile,omitempty"`
}

// FinishRequest 为老化后出货收尾请求。
type FinishRequest struct {
	FinishAction string `json:"finish_action"` // none / poweroff / reboot
	QCConfirmed  bool   `json:"qc_confirmed"`  // ipc-os 感官复检确认
	Operator     string `json:"operator"`
}

// Engine 实现方案 B（零 SSH 私钥）双 OS 产线工作流引擎。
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

// InspectWithStatus 直接复用探测阶段已获取的 StatusResponse 组装主板快照并执行必要的校时检查，
// 避免对满载老化板重复请求第二遍 /api/v1/status。
func (e *Engine) InspectWithStatus(ctx context.Context, ip string, st proto.StatusResponse) BoardSnapshot {
	snap := BoardSnapshot{
		IP:           ip,
		UpdatedAtUTC: e.now().Format(time.RFC3339),
		Connected:    true,
	}
	snap.Profile = board.Profile{
		Board:    st.Board,
		OSFamily: st.OSFamily,
		MACCount: st.MACCount,
	}
	if snap.Profile.MACCount <= 0 {
		snap.Profile = board.DetectProfile(st.Board)
	}
	snap.Stage = st.Stage
	snap.SN = st.SN
	snap.BootNonce = st.BootNonce
	snap.Device = st.Device
	snap.Aging = st.Aging
	snap.QCFail = st.QCFail
	snap.RecentLog = st.RecentLog
	snap.CertVerified = st.CertVerified
	snap.CertNote = st.CertNote
	snap.AgingFail = st.AgingFail
	snap.AgingScreen = st.AgingScreen
	snap.AgingSummary = st.AgingSummary
	enrichAgingFromFallback(&snap)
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

	// 主动校时检查：年份 < 2026 或偏差 > 60s 时调用 POST /api/v1/sync-time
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

// enrichAgingFromFallback 针对断电重启后的老化失败板（或未刷固件的旧版板端 agent），
// 从 aging_fail 与 aging_screen 回填失败状态、时长、峰值温度与负载明细，
// 避免页面出现 0/0 分钟、0°C、0% 或被旧 PASS 覆盖的误导展示。
func enrichAgingFromFallback(snap *BoardSnapshot) {
	if snap == nil {
		return
	}
	if strings.TrimSpace(snap.AgingFail) != "" {
		parsed := proto.ParseAgingFailText(snap.AgingFail)
		if snap.Aging.Status != "fail" {
			// 旧板端或陈旧 PASS/running 数据整体丢弃，避免旧 Loads/TempC/ElapsedS 污染失败视图
			snap.Aging = parsed
		} else {
			if snap.Aging.FailReason == "" && parsed.FailReason != "" {
				snap.Aging.FailReason = parsed.FailReason
			}
			if snap.Aging.ElapsedS == 0 && parsed.ElapsedS > 0 {
				snap.Aging.ElapsedS = parsed.ElapsedS
			}
			if snap.Aging.TargetS == 0 && parsed.TargetS > 0 {
				snap.Aging.TargetS = parsed.TargetS
			}
			if snap.Aging.MaxTempC == 0 && parsed.MaxTempC > 0 {
				snap.Aging.MaxTempC = parsed.MaxTempC
			}
			if snap.Aging.FinishedAt == "" && parsed.FinishedAt != "" {
				snap.Aging.FinishedAt = parsed.FinishedAt
			}
		}
	}
	if snap.Aging.TempC == 0 && snap.Device.TempC > 0 &&
		(snap.Aging.Status != "" && snap.Aging.Status != "idle" || strings.TrimSpace(snap.AgingFail) != "") {
		snap.Aging.TempC = snap.Device.TempC
	}
	if len(snap.Aging.Loads) == 0 && strings.TrimSpace(snap.AgingScreen) != "" {
		snap.Aging.Loads = proto.ParseAgingScreenLoads(snap.AgingScreen)
	}
}

// ProvisionAndSign 执行方案 B 的 PCBA 原子写号发证流：
// 1. POST /api/v1/provision-csr（带 boot_nonce + expected_stage）
// 2. PC 本地 HTTPS POST 平台 /api/v3/pki/factory/sign（令牌永不离开 PC）
// 3. POST /api/v1/cert-install（灌入 + 验签 + 推进 pcba-pass）
// 4. 写 14 列当日台账 CSV（不含令牌）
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
		e.appendLedger(ledger.Record{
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
	// T4：写操作前先预检台账目录可写，不可写则直接阻断不碰主板
	if e.Ledger != nil {
		if err := e.Ledger.CheckWritable(); err != nil {
			return res, err
		}
	}

	alreadyWrittenSameSN := snap.Stage == "pcba" && snap.SN == req.SN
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

// ResignPCBA 针对已处于 pcba-pass 但缺少有效证书的板子执行幂等补签（--reuse 不重复扣配额）。
func (e *Engine) ResignPCBA(ctx context.Context, snap BoardSnapshot, token, operator string) (ProvisionResult, error) {
	res := ProvisionResult{SN: snap.SN, StageAfter: snap.Stage}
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
	})
	if err != nil {
		e.appendLedger(ledger.Record{
			Station: "pcba-resign", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
			DeviceSN: snap.SN, StageBefore: "pcba-pass", StageAfter: "pcba-pass",
			Result: "FAIL", ErrorMessage: err.Error(), Operator: operator,
		}, token)
		return res, err
	}

	issued, err := e.PKI.FactorySign(ctx, provResp.CSR, token, nil)
	if err != nil {
		e.appendLedger(ledger.Record{
			Station: "pcba-resign", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
			DeviceSN: snap.SN, StageBefore: "pcba-pass", StageAfter: "pcba-pass",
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
		e.appendLedger(ledger.Record{
			Station: "pcba-resign", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
			DeviceSN: snap.SN, StageBefore: "pcba-pass", StageAfter: "pcba-pass",
			Result: "FAIL", ErrorMessage: err.Error(), Operator: operator,
		}, token)
		return res, err
	}

	var lerr error
	res.LedgerFile, lerr = e.appendLedger(ledger.Record{
		Station: "pcba-resign", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
		DeviceSN: snap.SN, CertSN: res.CertSN, CertExpiresAt: res.CertExpiresAt,
		StageBefore: "pcba-pass", StageAfter: "pcba-pass", Result: "PASS", Operator: operator,
	}, token)
	if lerr != nil {
		res.LedgerError = lerr.Error()
		res.NeedsReconcile = true
	}
	return res, nil
}

// Finish 执行老化后出货收尾（POST /api/v1/finish：aging-pass -> shipped）。
func (e *Engine) Finish(ctx context.Context, snap BoardSnapshot, req FinishRequest) (FinishResult, error) {
	var out FinishResult
	if snap.Stage != "aging-pass" {
		return out, fmt.Errorf("当前阶段为 %s，出货收尾仅允许在 aging-pass 执行", stageLabel(snap.Stage))
	}
	if snap.Profile.OSFamily == "ipc-os" && !req.QCConfirmed {
		return out, errors.New("ipc-os 出货前必须先确认已完成 factory-qc 感官复检")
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
	if _, err := e.Agent.Finish(ctx, snap.IP, proto.FinishRequest{
		BootNonce:     snap.BootNonce,
		ExpectedStage: "aging-pass",
		Action:        action,
		QCConfirmed:   req.QCConfirmed,
	}); err != nil {
		_, _ = e.appendLedger(ledger.Record{
			Station: "finish", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
			DeviceSN: snap.SN, StageBefore: "aging-pass", StageAfter: "aging-pass",
			Result: "FAIL", ErrorMessage: err.Error(), Operator: req.Operator,
		})
		return out, fmt.Errorf("出货收尾失败: %w", err)
	}
	f, lerr := e.appendLedger(ledger.Record{
		Station: "finish", Board: snap.Profile.Board, OSFamily: snap.Profile.OSFamily,
		DeviceSN: snap.SN, StageBefore: "aging-pass", StageAfter: "shipped",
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
		} else if !it.Pass {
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
