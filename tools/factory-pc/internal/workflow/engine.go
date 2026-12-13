package workflow

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"umi-factory-pc/internal/board"
	"umi-factory-pc/internal/ledger"
	"umi-factory-pc/internal/pki"
	"umi-factory-pc/internal/sshclient"
)

// PKISigner 抽象平台直签接口，便于单测使用 mock 平台。
type PKISigner interface {
	FactorySign(ctx context.Context, csrJSON []byte, token string, macs []string) (pki.IssuedCertificate, error)
}

// BoardSnapshot 为 PC 探测到的主板当前完整状态，供 Web 大屏渲染。
type BoardSnapshot struct {
	IP            string            `json:"ip"`
	Connected     bool              `json:"connected"`
	Profile       board.Profile     `json:"profile"`
	Stage         string            `json:"stage"` // "" / pcba / pcba-pass / aging / aging-pass / shipped
	SN            string            `json:"sn"`
	ClockSynced   bool              `json:"clock_synced"`
	ClockNote     string            `json:"clock_note,omitempty"`
	Result        board.TestSummary `json:"result"`
	CertVerified  bool              `json:"cert_verified"`
	CertNote      string            `json:"cert_note,omitempty"`
	AgingScreen   string            `json:"aging_screen,omitempty"`
	AgingFail     string            `json:"aging_fail,omitempty"`
	AgingSummary  string            `json:"aging_summary,omitempty"`
	Error         string            `json:"error,omitempty"`
	UpdatedAtUTC  string            `json:"updated_at_utc"`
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
	SN            string `json:"sn"`
	MAC1          string `json:"mac1"`
	MAC2          string `json:"mac2"`
	CertSN        string `json:"cert_sn"`
	CertExpiresAt string `json:"cert_expires_at"`
	StageAfter    string `json:"stage_after"`
	SkippedWrite  bool   `json:"skipped_write"`
	LedgerFile    string `json:"ledger_file,omitempty"`
}

// FinishRequest 为老化后出货收尾请求。
type FinishRequest struct {
	FinishAction string `json:"finish_action"` // none / poweroff / reboot
	QCConfirmed  bool   `json:"qc_confirmed"`  // ipc-os 感官复检确认
	Operator     string `json:"operator"`
}

// Engine 实现 factory-test-pc-v3.md 规定的双 OS 产线工作流引擎。
type Engine struct {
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

// SyncClock 检测板端 UTC 时间，年份 < 2026 或与 PC 偏差 > 60s 时主动校时。
func (e *Engine) SyncClock(ctx context.Context, r sshclient.Runner) (synced bool, note string, err error) {
	out, _, err := r.Exec(ctx, "date -u '+%Y %s'")
	if err != nil {
		return false, "", fmt.Errorf("读取主板时间失败: %w", err)
	}
	fields := strings.Fields(strings.TrimSpace(out))
	if len(fields) < 2 {
		return false, "", fmt.Errorf("主板时间输出异常: %q", strings.TrimSpace(out))
	}
	year, err1 := strconv.Atoi(fields[0])
	epoch, err2 := strconv.ParseInt(fields[1], 10, 64)
	if err1 != nil || err2 != nil {
		return false, "", fmt.Errorf("解析主板时间失败: %q", strings.TrimSpace(out))
	}
	pcNow := e.now()
	diff := math.Abs(float64(pcNow.Unix() - epoch))
	if year >= 2026 && diff <= 60 {
		return false, fmt.Sprintf("时间正常（偏差 %.0fs）", diff), nil
	}
	target := pcNow.Format("2006-01-02 15:04:05")
	cmd := fmt.Sprintf("date -u -s '%s' >/dev/null && (hwclock -w >/dev/null 2>&1 || true)", target)
	if _, stderr, err := r.Exec(ctx, cmd); err != nil {
		return false, "", fmt.Errorf("主动校时失败: %v %s", err, strings.TrimSpace(stderr))
	}
	return true, fmt.Sprintf("已校时为 %s UTC（原年份 %d，偏差 %.0fs）", target, year, diff), nil
}

// Inspect 建连后全面探测主板板型、阶段、时间、测试项与证书状态。
func (e *Engine) Inspect(ctx context.Context, r sshclient.Runner, ip string) (BoardSnapshot, error) {
	snap := BoardSnapshot{
		IP:           ip,
		Connected:    true,
		UpdatedAtUTC: e.now().Format(time.RFC3339),
	}

	boardOut, _, _ := r.Exec(ctx, "cat /etc/nvr/board 2>/dev/null || true")
	snap.Profile = board.DetectProfile(boardOut)

	stageOut, stderr, err := r.Exec(ctx, "factory-ctl stage")
	if err != nil {
		snap.Error = fmt.Sprintf("读取主板阶段失败: %v %s", err, strings.TrimSpace(stderr))
		return snap, errors.New(snap.Error)
	}
	snap.Stage, snap.SN = board.ParseStage(stageOut)

	if synced, note, err := e.SyncClock(ctx, r); err == nil {
		snap.ClockSynced = synced
		snap.ClockNote = note
	} else {
		snap.ClockNote = err.Error()
	}

	// 读取测试结果（PCBA 阶段必读；其他阶段用于补充 board/SN 信息）
	if resOut, _, err := r.Exec(ctx, "factory-ctl result"); err == nil {
		snap.Result = board.ParseResult(resOut)
		if snap.Profile.Board == "" && snap.Result.Board != "" {
			snap.Profile = board.DetectProfile(snap.Result.Board)
		}
		if snap.SN == "" && snap.Result.SN != "" {
			snap.SN = snap.Result.SN
		}
	}

	// 若尚未拿到 SN，尝试从设备树读取
	if snap.SN == "" {
		if dtSN, _, err := r.Exec(ctx, "tr -d '\\0\\r\\n' < /proc/device-tree/serial-number 2>/dev/null || true"); err == nil {
			if s := strings.TrimSpace(dtSN); len(s) == 16 {
				snap.SN = s
			}
		}
	}

	switch snap.Stage {
	case "pcba-pass", "aging-pass":
		if snap.SN != "" {
			out, serr, verr := r.Exec(ctx, fmt.Sprintf("factory-ctl cert-verify %s", shellQuote(snap.SN)))
			if verr == nil {
				snap.CertVerified = true
				snap.CertNote = firstNonEmpty(out, "证书与 OP-TEE 私钥校验通过")
			} else {
				snap.CertVerified = false
				snap.CertNote = firstNonEmpty(serr, out, verr.Error())
			}
		}
		if snap.Stage == "aging-pass" {
			if agOut, _, err := r.Exec(ctx, "cat /userdata/.factory-ctl-aging.json 2>/dev/null || true"); err == nil {
				snap.AgingSummary = strings.TrimSpace(agOut)
			}
		}
	case "aging":
		if failOut, _, err := r.Exec(ctx, "cat /userdata/.factory-ctl-aging-fail 2>/dev/null || true"); err == nil {
			snap.AgingFail = strings.TrimSpace(failOut)
		}
		if scrOut, _, err := r.Exec(ctx, "cat /run/factory-ctl/aging/screen 2>/dev/null || true"); err == nil {
			snap.AgingScreen = strings.TrimSpace(scrOut)
		}
	}

	return snap, nil
}

// ProvisionAndSign 执行 factory-test-pc-v3.md §2.2 的 9 步 PCBA 原子写号发证流程。
func (e *Engine) ProvisionAndSign(ctx context.Context, r sshclient.Runner, snap BoardSnapshot, req ProvisionRequest) (ProvisionResult, error) {
	req.SN = strings.TrimSpace(req.SN)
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

	// 断网重扫幂等：若主板已处于 stage=pcba 且已写入相同 SN，跳过 provision --defer-pass 直接复用密钥重签
	alreadyWrittenSameSN := snap.Stage == "pcba" && snap.SN == req.SN
	if alreadyWrittenSameSN {
		res.SkippedWrite = true
	} else {
		if !snap.Result.FullPass {
			return failRecord(errors.New("主板尚未通过全部单项测试（full PASS），禁止写号"))
		}
		var provCmd string
		if snap.Profile.MACCount >= 2 {
			provCmd = fmt.Sprintf("factory-ctl provision --defer-pass %s %s %s",
				shellQuote(req.SN), shellQuote(req.MAC1), shellQuote(req.MAC2))
		} else {
			provCmd = fmt.Sprintf("factory-ctl provision --defer-pass %s %s",
				shellQuote(req.SN), shellQuote(req.MAC1))
		}
		if out, stderr, err := r.Exec(ctx, provCmd); err != nil {
			return failRecord(fmt.Errorf("主板写号失败: %s", firstNonEmpty(stderr, out, err.Error())))
		}
		res.StageAfter = "pcba"
	}

	// 第 6-8 步：盒内生密出 CSR → PC HTTPS 直签 → 灌入证书并验签
	issued, err := e.signAndInstall(ctx, r, req.SN, req.MAC1, req.MAC2, req.Token)
	if err != nil {
		return failRecord(err)
	}
	res.CertSN = issued.CertificateSN
	res.CertExpiresAt = issued.ExpiresAtUTC()

	// 第 9 步：验签全部通过后才推进 stage -> pcba-pass
	if out, stderr, err := r.Exec(ctx, "factory-ctl stage set pcba-pass"); err != nil {
		return failRecord(fmt.Errorf("推进 stage 至 pcba-pass 失败: %s", firstNonEmpty(stderr, out, err.Error())))
	}
	res.StageAfter = "pcba-pass"

	res.LedgerFile = e.appendLedger(ledger.Record{
		Station:       "pcba",
		Board:         snap.Profile.Board,
		OSFamily:      snap.Profile.OSFamily,
		DeviceSN:      req.SN,
		MAC1:          req.MAC1,
		MAC2:          req.MAC2,
		CertSN:        res.CertSN,
		CertExpiresAt: res.CertExpiresAt,
		StageBefore:   stageLabel(snap.Stage),
		StageAfter:    "pcba-pass",
		Result:        "PASS",
		Operator:      req.Operator,
	}, req.Token)

	return res, nil
}

// ResignPCBA 针对已处于 pcba-pass 但缺少有效证书的板子执行幂等补签（--reuse 不重复扣配额）。
func (e *Engine) ResignPCBA(ctx context.Context, r sshclient.Runner, snap BoardSnapshot, token, operator string) (ProvisionResult, error) {
	res := ProvisionResult{
		SN:         snap.SN,
		StageAfter: snap.Stage,
	}
	if snap.Stage != "pcba-pass" {
		return res, fmt.Errorf("当前阶段为 %s，补签仅适用于 pcba-pass", stageLabel(snap.Stage))
	}
	if strings.TrimSpace(snap.SN) == "" {
		return res, errors.New("未读取到主板 SN，无法补签")
	}
	if strings.TrimSpace(token) == "" {
		return res, errors.New("未设置产测令牌（factory_token）")
	}
	issued, err := e.signAndInstall(ctx, r, snap.SN, "", "", token)
	if err != nil {
		e.appendLedger(ledger.Record{
			Station:      "pcba-resign",
			Board:        snap.Profile.Board,
			OSFamily:     snap.Profile.OSFamily,
			DeviceSN:     snap.SN,
			StageBefore:  "pcba-pass",
			StageAfter:   "pcba-pass",
			Result:       "FAIL",
			ErrorMessage: err.Error(),
			Operator:     operator,
		}, token)
		return res, err
	}
	res.CertSN = issued.CertificateSN
	res.CertExpiresAt = issued.ExpiresAtUTC()
	res.LedgerFile = e.appendLedger(ledger.Record{
		Station:       "pcba-resign",
		Board:         snap.Profile.Board,
		OSFamily:      snap.Profile.OSFamily,
		DeviceSN:      snap.SN,
		CertSN:        res.CertSN,
		CertExpiresAt: res.CertExpiresAt,
		StageBefore:   "pcba-pass",
		StageAfter:    "pcba-pass",
		Result:        "PASS",
		Operator:      operator,
	}, token)
	return res, nil
}

// Finish 执行老化后出货收尾（aging-pass -> shipped）。
func (e *Engine) Finish(ctx context.Context, r sshclient.Runner, snap BoardSnapshot, req FinishRequest) (string, error) {
	if snap.Stage != "aging-pass" {
		return "", fmt.Errorf("当前阶段为 %s，出货收尾仅允许在 aging-pass 执行", stageLabel(snap.Stage))
	}
	if snap.Profile.OSFamily == "ipc-os" && !req.QCConfirmed {
		return "", errors.New("ipc-os 出货前必须先确认已完成 factory-qc 感官复检")
	}
	var cmd string
	switch req.FinishAction {
	case "", "none":
		cmd = "factory-ctl finish --no-poweroff"
	case "reboot":
		cmd = "factory-ctl finish --reboot"
	case "poweroff":
		cmd = "factory-ctl finish"
	default:
		return "", fmt.Errorf("不支持的 finish_action: %s", req.FinishAction)
	}
	out, stderr, err := r.Exec(ctx, cmd)
	if err != nil {
		msg := firstNonEmpty(stderr, out, err.Error())
		e.appendLedger(ledger.Record{
			Station:      "finish",
			Board:        snap.Profile.Board,
			OSFamily:     snap.Profile.OSFamily,
			DeviceSN:     snap.SN,
			StageBefore:  "aging-pass",
			StageAfter:   "aging-pass",
			Result:       "FAIL",
			ErrorMessage: msg,
			Operator:     req.Operator,
		})
		return "", fmt.Errorf("出货收尾失败: %s", msg)
	}
	ledgerFile := e.appendLedger(ledger.Record{
		Station:     "finish",
		Board:       snap.Profile.Board,
		OSFamily:    snap.Profile.OSFamily,
		DeviceSN:    snap.SN,
		StageBefore: "aging-pass",
		StageAfter:  "shipped",
		Result:      "PASS",
		Operator:    req.Operator,
	})
	return ledgerFile, nil
}

// signAndInstall 封装第 6-8 步：csr → PC HTTPS 直签 → 板端 0600 临时目录 cert-install → cert-verify。
func (e *Engine) signAndInstall(ctx context.Context, r sshclient.Runner, sn, mac1, mac2, token string) (pki.IssuedCertificate, error) {
	csrCmd := fmt.Sprintf("factory-ctl csr %s", shellQuote(sn))
	if mac1 != "" {
		csrCmd = fmt.Sprintf("factory-ctl csr %s %s", shellQuote(sn), shellQuote(mac1))
	}
	csrOut, csrErr, err := r.Exec(ctx, csrCmd)
	if err != nil {
		return pki.IssuedCertificate{}, fmt.Errorf("主板生成 CSR 失败: %s", firstNonEmpty(csrErr, csrOut, err.Error()))
	}
	csrJSON := extractJSONObject(csrOut)
	if csrJSON == "" {
		return pki.IssuedCertificate{}, fmt.Errorf("主板 CSR 输出不含有效 JSON: %s", strings.TrimSpace(csrOut))
	}

	var macs []string
	if mac1 != "" {
		macs = append(macs, mac1)
	}
	if mac2 != "" {
		macs = append(macs, mac2)
	}
	issued, err := e.PKI.FactorySign(ctx, []byte(csrJSON), token, macs)
	if err != nil {
		return pki.IssuedCertificate{}, err
	}

	// 通过 base64 安全写入板端 /tmp 临时目录（0700 目录 + 0600 文件，trap 退出即删）
	certB64 := base64.StdEncoding.EncodeToString([]byte(issued.CertificatePEM))
	caB64 := base64.StdEncoding.EncodeToString([]byte(issued.CAChainPEM))
	installScript := fmt.Sprintf(
		"set -eu; umask 077; tmp=$(mktemp -d /tmp/factory-pc.XXXXXX); trap 'rm -rf \"$tmp\"' EXIT INT TERM; "+
			"printf '%%s' %s | base64 -d > \"$tmp/device.crt\"; chmod 600 \"$tmp/device.crt\"; ",
		shellQuote(certB64),
	)
	if strings.TrimSpace(issued.CAChainPEM) != "" {
		installScript += fmt.Sprintf(
			"printf '%%s' %s | base64 -d > \"$tmp/ca-chain.pem\"; chmod 600 \"$tmp/ca-chain.pem\"; "+
				"factory-ctl cert-install \"$tmp/device.crt\" \"$tmp/ca-chain.pem\" %s",
			shellQuote(caB64), shellQuote(sn),
		)
	} else {
		installScript += fmt.Sprintf(
			"factory-ctl cert-install \"$tmp/device.crt\" '' %s",
			shellQuote(sn),
		)
	}
	if out, stderr, err := r.Exec(ctx, installScript); err != nil {
		return pki.IssuedCertificate{}, fmt.Errorf("灌入设备证书失败: %s", firstNonEmpty(stderr, out, err.Error()))
	}

	if out, stderr, err := r.Exec(ctx, fmt.Sprintf("factory-ctl cert-verify %s", shellQuote(sn))); err != nil {
		return pki.IssuedCertificate{}, fmt.Errorf("设备证书验签失败: %s", firstNonEmpty(stderr, out, err.Error()))
	}
	return issued, nil
}

func (e *Engine) appendLedger(rec ledger.Record, secretTokens ...string) string {
	if e.Ledger == nil {
		return ""
	}
	f, _ := e.Ledger.Append(rec, secretTokens...)
	return f
}

func stageLabel(s string) string {
	if s == "" {
		return "<empty>"
	}
	return s
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func extractJSONObject(s string) string {
	start := strings.Index(s, "{")
	end := strings.LastIndex(s, "}")
	if start < 0 || end < start {
		return ""
	}
	return strings.TrimSpace(s[start : end+1])
}
