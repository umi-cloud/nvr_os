package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"factory-pc/internal/board"
	"factory-pc/internal/proto"
)

const (
	DefaultFactoryCtlBin  = "/usr/local/sbin/factory-ctl"
	DefaultBoardFile      = "/etc/nvr/board"
	DefaultDTSerialFile   = "/proc/device-tree/serial-number"
	DefaultAgingFailFile  = "/userdata/.factory-ctl-aging-fail"
	DefaultAgingScrFile   = "/run/factory-ctl/aging/screen"
	DefaultAgingJSONFile  = "/userdata/.factory-ctl-aging.json"
	DefaultPCAttachedFile = "/run/factory-ctl/pc-attached"

	defaultWriteTimeout = 60 * time.Second
	ipcQCRunTimeout     = 330 * time.Second
)

// ErrShippedBlocked 表示设备已出货（或老开发板“空 stage + 非空 SN”），硬锁禁止启动或提供服务。
var ErrShippedBlocked = errors.New("device is shipped or already provisioned without factory stage; refusing to run factory-agent")

// Executor 抽象受限子命令执行，真实实现严格使用 exec.CommandContext 固定参数数组，绝不拼 shell。
type Executor interface {
	Run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error)
}

// OSExecutor 使用 os/exec 直接执行受限二进制。
type OSExecutor struct{}

func (OSExecutor) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	configureProcessGroup(cmd)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

// Options 配置板端 factory-agent。
type Options struct {
	FactoryCtlBin  string
	FactoryKey     string
	Exec           Executor
	ReadFile       func(path string) ([]byte, error)
	PCAttachedFile string // 非空时在收到 /api/v1/status 后创建/刷新标记，通知 factory-ctl finish/qc 交由 PC 放行
	QCReportFile   string // 非空时供 /api/v1/qc/run 超时/异常退出兜底覆写 qc.json（避免永久滞留 running）
	Now            func() time.Time
	WriteTimeout   time.Duration       // 写接口独立超时（默认 60s，脱离 HTTP 请求上下文）
	OnFinish       func(action string) // 写完 HTTP 200 响应后异步触发退出与关机/重启
}

// Server 为板端受限产测代理（6 个固定 HTTP 接口，无任意命令执行）。
type Server struct {
	ctlBin         string
	factoryKey     string
	bootNonce      string
	exec           Executor
	readFile       func(path string) ([]byte, error)
	nowFn          func() time.Time
	writeTimeout   time.Duration
	onFinish       func(action string)
	pcAttachedFile string
	qcReportFile   string
	pcAttachedMu   sync.Mutex

	opMu sync.Mutex // 串行化写号/发证/收尾等写操作（锁序严格 opMu -> qcMu）

	qcMu      sync.Mutex // 防止 POST /api/v1/qc/run 与 POST /api/v1/finish 双向并发竞态
	qcRunning bool
	finishing bool
	qcWG      sync.WaitGroup

	certCacheMu       sync.Mutex // 缓存 cert-verify 成功结果，避免老化满载期每 2s fork nvr-edge/OP-TEE
	certCacheSN       string
	certCacheVerified bool
	certCacheNote     string
	certCacheAt       time.Time
}

const certVerifyCacheTTL = 60 * time.Second

func (s *Server) invalidateCertCache() {
	s.certCacheMu.Lock()
	s.certCacheSN = ""
	s.certCacheVerified = false
	s.certCacheNote = ""
	s.certCacheAt = time.Time{}
	s.certCacheMu.Unlock()
}

func (s *Server) verifyCertCached(ctx context.Context, sn string) (bool, string) {
	now := s.nowFn()
	s.certCacheMu.Lock()
	if s.certCacheVerified && s.certCacheSN == sn && now.Sub(s.certCacheAt) < certVerifyCacheTTL {
		note := s.certCacheNote
		s.certCacheMu.Unlock()
		return true, note
	}
	s.certCacheMu.Unlock()

	out, serr, verr := s.exec.Run(ctx, s.ctlBin, "cert-verify", sn)
	if verr == nil {
		note := firstNonEmpty(out, "证书与 OP-TEE 私钥校验通过")
		s.certCacheMu.Lock()
		s.certCacheSN = sn
		s.certCacheVerified = true
		s.certCacheNote = note
		s.certCacheAt = s.nowFn()
		s.certCacheMu.Unlock()
		return true, note
	}
	return false, firstNonEmpty(serr, out, verr.Error())
}

// NewServer 创建板端代理，并在初始化时生成 128-bit 随机 boot_nonce。
func NewServer(opts Options) (*Server, error) {
	var nonceBytes [16]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		return nil, fmt.Errorf("生成 boot_nonce 失败: %w", err)
	}
	bin := strings.TrimSpace(opts.FactoryCtlBin)
	if bin == "" {
		bin = DefaultFactoryCtlBin
	}
	ex := opts.Exec
	if ex == nil {
		ex = OSExecutor{}
	}
	rf := opts.ReadFile
	pcAttached := strings.TrimSpace(opts.PCAttachedFile)
	qcReport := strings.TrimSpace(opts.QCReportFile)
	if rf == nil {
		rf = os.ReadFile
		if pcAttached == "" {
			pcAttached = DefaultPCAttachedFile
		}
		if qcReport == "" {
			qcReport = DefaultQCReportFile
		}
	}
	nf := opts.Now
	if nf == nil {
		nf = time.Now
	}
	wt := opts.WriteTimeout
	if wt <= 0 {
		wt = defaultWriteTimeout
	}
	return &Server{
		ctlBin:         bin,
		factoryKey:     strings.TrimSpace(opts.FactoryKey),
		bootNonce:      hex.EncodeToString(nonceBytes[:]),
		exec:           ex,
		readFile:       rf,
		nowFn:          nf,
		writeTimeout:   wt,
		onFinish:       opts.OnFinish,
		pcAttachedFile: pcAttached,
		qcReportFile:   qcReport,
	}, nil
}

func (s *Server) writeContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), s.writeTimeout)
}

func (s *Server) qcRunTimeout(prof board.Profile) time.Duration {
	if prof.OSFamily == "ipc-os" && s.writeTimeout == defaultWriteTimeout {
		return ipcQCRunTimeout
	}
	return s.writeTimeout
}

func (s *Server) isQCRunning() bool {
	s.qcMu.Lock()
	defer s.qcMu.Unlock()
	return s.qcRunning
}

// WaitQC 等待已触发的后台整机快检任务退出（供测试回收 goroutine 使用）。
func (s *Server) WaitQC() {
	s.qcWG.Wait()
}

// BootNonce 返回本次启动生成的 128-bit 随机防串台标识。
func (s *Server) BootNonce() string { return s.bootNonce }

// CheckAllowed 执行启动前与写操作前的硬锁检查：
// 严格只认 factory-ctl stage 返回的出厂存储区真实产品 SN（严禁读取 /proc/device-tree/serial-number 芯片序号，避免误杀全新空板）。
// stage == shipped 或（stage == "" 且出厂存储区已有真实 SN）一律硬拒。
func (s *Server) CheckAllowed(ctx context.Context) (stage string, sn string, err error) {
	info, err := s.readStageInfo(ctx)
	if err != nil {
		return "", "", err
	}
	if info.Stage == "shipped" || (info.Stage == "" && info.SN != "") {
		return info.Stage, info.SN, ErrShippedBlocked
	}
	return info.Stage, info.SN, nil
}

func (s *Server) readStageInfo(ctx context.Context) (board.StageInfo, error) {
	stageOut, stderr, err := s.exec.Run(ctx, s.ctlBin, "stage")
	if err != nil {
		return board.StageInfo{}, fmt.Errorf("读取 factory-ctl stage 失败: %v %s", err, strings.TrimSpace(stderr))
	}
	info := board.ParseStageInfo(stageOut)
	// 兼容旧版单行 stage 输出（仅在未输出 sn 键时尝试从 factory-ctl result 摘要补读出厂 SN，绝不读设备树芯片序号）
	if info.SN == "" && !strings.Contains(strings.ToLower(stageOut), "sn") {
		if resOut, _, rerr := s.exec.Run(ctx, s.ctlBin, "result"); rerr == nil {
			info.SN = board.ParseResult(resOut).SN
		}
	}
	return info, nil
}

// Handler 返回仅包含 6 个白名单 HTTP 路由的处理器。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(proto.PathStatus, s.withKey(s.handleStatus))
	mux.HandleFunc(proto.PathSyncTime, s.withKey(s.handleSyncTime))
	mux.HandleFunc(proto.PathProvisionCSR, s.withKey(s.handleProvisionCSR))
	mux.HandleFunc(proto.PathCertInstall, s.withKey(s.handleCertInstall))
	mux.HandleFunc(proto.PathFinish, s.withKey(s.handleFinish))
	mux.HandleFunc(proto.PathQCRun, s.withKey(s.handleQCRun))
	return mux
}

func (s *Server) withKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.factoryKey != "" {
			got := strings.TrimSpace(r.Header.Get(proto.HeaderFactoryKey))
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.factoryKey)) != 1 {
				writeError(w, http.StatusUnauthorized, "unauthorized", "X-Factory-Key 校验失败")
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "仅支持 GET")
		return
	}
	ctx := r.Context()
	info, err := s.readStageInfo(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "stage_read_failed", err.Error())
		return
	}
	if info.Stage == "shipped" || (info.Stage == "" && info.SN != "") {
		writeError(w, http.StatusForbidden, "shipped", ErrShippedBlocked.Error())
		return
	}
	stage, sn := info.Stage, info.SN
	s.markPCAttached()

	prof := s.detectProfile(ctx)
	resOut, _, _ := s.exec.Run(ctx, s.ctlBin, "result")
	summary := board.ParseResult(resOut)
	if prof.Board == "" && summary.Board != "" {
		prof = board.DetectProfile(summary.Board)
	}
	if sn == "" && summary.SN != "" {
		sn = summary.SN
	}

	resp := proto.StatusResponse{
		OK:         true,
		OSFamily:   prof.OSFamily,
		Board:      prof.Board,
		MACCount:   prof.MACCount,
		Stage:      stage,
		SN:         sn,
		MAC1:       info.MAC1,
		MAC2:       info.MAC2,
		BootNonce:  s.bootNonce,
		UTCTime:    s.nowFn().UTC().Format(time.RFC3339),
		Device:     s.collectDeviceInfo(ctx),
		FullPass:   summary.FullPass,
		Overall:    summary.Status,
		Items:      summary.Items,
		Aging:      s.collectAgingStatus(stage),
		QC:         s.collectQCStatus(sn),
		QCRequired: prof.OSFamily == "ipc-os",
		QCFail:     s.readTrimmed(DefaultQCFailFile),
		RecentLog:  s.readRecentLog(),
	}

	switch stage {
	case "pcba-pass", "aging-pass":
		if sn != "" {
			resp.CertVerified, resp.CertNote = s.verifyCertCached(ctx, sn)
		}
		if stage == "pcba-pass" {
			// 真实 vendor_storage 在老化中与老化失败后 stage 均为 pcba-pass，必须同步读取老化失败/屏幕现场
			resp.AgingFail = s.readTrimmed(DefaultAgingFailFile)
			resp.AgingScreen = s.readTrimmed(DefaultAgingScrFile)
			if resp.AgingScreen == "" && resp.AgingFail != "" {
				resp.AgingScreen = s.readTrimmed(DefaultAgingFailFile + ".screen")
			}
		}
		if stage == "aging-pass" {
			resp.AgingSummary = s.readTrimmed(DefaultAgingJSONFile)
		}
	case "aging":
		resp.AgingFail = s.readTrimmed(DefaultAgingFailFile)
		resp.AgingScreen = s.readTrimmed(DefaultAgingScrFile)
		if resp.AgingScreen == "" && resp.AgingFail != "" {
			resp.AgingScreen = s.readTrimmed(DefaultAgingFailFile + ".screen")
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSyncTime(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "仅支持 POST")
		return
	}
	var req proto.SyncTimeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "请求 JSON 无效")
		return
	}
	if req.BootNonce != s.bootNonce {
		writeError(w, http.StatusConflict, "boot_nonce_mismatch", "boot_nonce 不匹配（可能已换板或重启），请刷新后重试")
		return
	}
	target, err := time.Parse(time.RFC3339, strings.TrimSpace(req.UTCRFC3339))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "utc_rfc3339 格式无效")
		return
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	curStage, _, err := s.CheckAllowed(ctx)
	if err != nil {
		writeCheckAllowedError(w, err)
		return
	}

	cur := s.nowFn().UTC()
	diff := math.Abs(target.UTC().Sub(cur).Seconds())
	if cur.Year() >= 2026 && diff <= 60 {
		writeJSON(w, http.StatusOK, proto.SyncTimeResponse{
			OK:      true,
			Synced:  false,
			UTCTime: cur.Format(time.RFC3339),
		})
		return
	}

	dateArg := target.UTC().Format("2006-01-02 15:04:05")
	if _, stderr, err := s.exec.Run(ctx, "date", "-u", "-s", dateArg); err != nil {
		writeError(w, http.StatusInternalServerError, "sync_time_failed", firstNonEmpty(stderr, err.Error()))
		return
	}
	// aging-pass 阶段不写回硬件 RTC，防止上位机校时覆盖掉电死电池的 rtc0 现场而绕过 qc_check_rtc
	if curStage != "aging-pass" {
		_, _, _ = s.exec.Run(ctx, "hwclock", "-w")
	}

	writeJSON(w, http.StatusOK, proto.SyncTimeResponse{
		OK:      true,
		Synced:  true,
		UTCTime: target.UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleProvisionCSR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "仅支持 POST")
		return
	}
	var req proto.ProvisionCSRRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "请求 JSON 无效")
		return
	}
	if req.BootNonce != s.bootNonce {
		writeError(w, http.StatusConflict, "boot_nonce_mismatch", "boot_nonce 不匹配（可能已换板或重启），请刷新后重试")
		return
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()
	defer s.invalidateCertCache()

	ctx, cancel := s.writeContext()
	defer cancel()
	info, err := s.readStageInfo(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "stage_read_failed", err.Error())
		return
	}
	if info.Stage == "shipped" || (info.Stage == "" && info.SN != "") {
		writeError(w, http.StatusForbidden, "shipped", ErrShippedBlocked.Error())
		return
	}
	curStage, curSN := info.Stage, info.SN
	if req.ExpectedStage != curStage {
		writeError(w, http.StatusConflict, "stage_mismatch",
			fmt.Sprintf("主板当前阶段为 %q，与预期 %q 不一致", curStage, req.ExpectedStage))
		return
	}

	prof := s.detectProfile(ctx)
	sn := strings.TrimSpace(req.SN)
	mac1 := strings.ToLower(strings.TrimSpace(req.MAC1))
	mac2 := strings.ToLower(strings.TrimSpace(req.MAC2))

	provisioned := false
	switch curStage {
	case "", "pcba":
		if err := board.ValidateIdentity(prof, sn, mac1, mac2); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_identity", err.Error())
			return
		}
		if curStage == "pcba" && curSN != "" {
			if curSN != sn {
				writeError(w, http.StatusConflict, "sn_mismatch",
					fmt.Sprintf("主板已写入 SN=%s，拒绝覆盖为不同 SN=%s", curSN, sn))
				return
			}
			// #3：同 SN 断网续办前必须同时核对已写 MAC 完整性（缺失或不一致立即 409 阻断转维修）
			if info.MAC1 == "" || info.MAC1 != mac1 {
				writeError(w, http.StatusConflict, "mac_mismatch",
					fmt.Sprintf("主板已写 MAC1=%q 与本次扫码 %q 不一致或缺失，禁止跳过写号，请转维修处理", info.MAC1, mac1))
				return
			}
			if prof.MACCount >= 2 && (info.MAC2 == "" || info.MAC2 != mac2) {
				writeError(w, http.StatusConflict, "mac_mismatch",
					fmt.Sprintf("主板已写 MAC2=%q 与本次扫码 %q 不一致或缺失，禁止跳过写号，请转维修处理", info.MAC2, mac2))
				return
			}
			// 断网重扫幂等：SN 与全部 MAC 完全一致，跳过重复 provision 直接复用 OP-TEE 密钥出 CSR
		} else {
			args := []string{"provision", "--defer-pass", sn, mac1}
			if prof.MACCount >= 2 {
				args = append(args, mac2)
			}
			out, stderr, err := s.exec.Run(ctx, s.ctlBin, args...)
			if err != nil {
				writeError(w, http.StatusUnprocessableEntity, "provision_failed", firstNonEmpty(stderr, out, err.Error()))
				return
			}
			provisioned = true
		}
	case "pcba-pass":
		// 补签态门禁：老化运行中/老化失败或当前证书已有效时一律 409 禁止补签
		ag := s.collectAgingStatus(curStage)
		if ag.Status == "running" || ag.Status == "fail" || s.readTrimmed(DefaultAgingFailFile) != "" {
			writeError(w, http.StatusConflict, "aging_active_or_failed", "主板处于老化中或老化失败态，禁止执行补签")
			return
		}
		if sn == "" || curSN == "" || curSN != sn {
			writeError(w, http.StatusConflict, "sn_mismatch",
				fmt.Sprintf("补签 SN=%q 与主板 SN=%q 不一致", sn, curSN))
			return
		}
		if _, _, verr := s.exec.Run(ctx, s.ctlBin, "cert-verify", sn); verr == nil {
			writeError(w, http.StatusConflict, "cert_already_valid", "设备证书已存在且校验通过，无需重复补签")
			return
		}
	default:
		writeError(w, http.StatusConflict, "invalid_stage",
			fmt.Sprintf("当前阶段 %q 不允许执行写号或生成 CSR", curStage))
		return
	}

	csrArgs := []string{"csr", sn}
	if mac1 != "" {
		csrArgs = append(csrArgs, mac1)
	}
	csrOut, csrErr, err := s.exec.Run(ctx, s.ctlBin, csrArgs...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "csr_failed", firstNonEmpty(csrErr, csrOut, err.Error()))
		return
	}
	csrJSON := extractJSONObject(csrOut)
	if csrJSON == "" || !json.Valid([]byte(csrJSON)) {
		writeError(w, http.StatusInternalServerError, "csr_invalid", "factory-ctl csr 未输出有效 JSON")
		return
	}

	writeJSON(w, http.StatusOK, proto.ProvisionCSRResponse{
		OK:          true,
		Provisioned: provisioned,
		CSR:         json.RawMessage(csrJSON),
	})
}

func (s *Server) handleCertInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "仅支持 POST")
		return
	}
	var req proto.CertInstallRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "请求 JSON 无效")
		return
	}
	if req.BootNonce != s.bootNonce {
		writeError(w, http.StatusConflict, "boot_nonce_mismatch", "boot_nonce 不匹配（可能已换板或重启），请刷新后重试")
		return
	}
	sn := strings.TrimSpace(req.SN)
	if sn == "" || strings.TrimSpace(req.CertificatePEM) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "缺少 sn 或 certificate_pem")
		return
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()
	defer s.invalidateCertCache()

	ctx, cancel := s.writeContext()
	defer cancel()
	curStage, _, err := s.CheckAllowed(ctx)
	if err != nil {
		writeCheckAllowedError(w, err)
		return
	}
	if req.ExpectedStage != curStage {
		writeError(w, http.StatusConflict, "stage_mismatch",
			fmt.Sprintf("主板当前阶段为 %q，与预期 %q 不一致", curStage, req.ExpectedStage))
		return
	}
	if curStage != "pcba" && curStage != "pcba-pass" {
		writeError(w, http.StatusConflict, "invalid_stage",
			fmt.Sprintf("当前阶段 %q 不允许灌入证书", curStage))
		return
	}
	if curStage == "pcba-pass" {
		ag := s.collectAgingStatus(curStage)
		if ag.Status == "running" || ag.Status == "fail" || s.readTrimmed(DefaultAgingFailFile) != "" {
			writeError(w, http.StatusConflict, "aging_active_or_failed", "主板处于老化中或老化失败态，禁止灌入证书")
			return
		}
	}

	tmpDir, err := os.MkdirTemp("", "factory-agent-*")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "tmp_failed", "创建临时目录失败: "+err.Error())
		return
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	_ = os.Chmod(tmpDir, 0o700)

	certPath := filepath.Join(tmpDir, "device.crt")
	if err := os.WriteFile(certPath, []byte(req.CertificatePEM), 0o600); err != nil {
		writeError(w, http.StatusInternalServerError, "tmp_failed", "写入临时证书失败: "+err.Error())
		return
	}
	caPath := ""
	if strings.TrimSpace(req.CAChainPEM) != "" {
		caPath = filepath.Join(tmpDir, "ca-chain.pem")
		if err := os.WriteFile(caPath, []byte(req.CAChainPEM), 0o600); err != nil {
			writeError(w, http.StatusInternalServerError, "tmp_failed", "写入临时 CA 链失败: "+err.Error())
			return
		}
	}

	if out, stderr, err := s.exec.Run(ctx, s.ctlBin, "cert-install", certPath, caPath, sn); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "cert_install_failed", firstNonEmpty(stderr, out, err.Error()))
		return
	}
	if out, stderr, err := s.exec.Run(ctx, s.ctlBin, "cert-verify", sn); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "cert_verify_failed", firstNonEmpty(stderr, out, err.Error()))
		return
	}

	nextStage := curStage
	if curStage == "pcba" {
		if out, stderr, err := s.exec.Run(ctx, s.ctlBin, "stage", "set", "pcba-pass"); err != nil {
			writeError(w, http.StatusInternalServerError, "stage_set_failed", firstNonEmpty(stderr, out, err.Error()))
			return
		}
		nextStage = "pcba-pass"
	}

	writeJSON(w, http.StatusOK, proto.CertInstallResponse{
		OK:       true,
		Verified: true,
		Stage:    nextStage,
	})
}

func (s *Server) handleFinish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "仅支持 POST")
		return
	}
	var req proto.FinishRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "请求 JSON 无效")
		return
	}
	if req.BootNonce != s.bootNonce {
		writeError(w, http.StatusConflict, "boot_nonce_mismatch", "boot_nonce 不匹配（可能已换板或重启），请刷新后重试")
		return
	}
	action := strings.TrimSpace(req.Action)
	if action == "" {
		action = "none"
	}
	switch action {
	case "none", "poweroff", "reboot":
	default:
		writeError(w, http.StatusBadRequest, "invalid_action", "action 仅支持 none / poweroff / reboot")
		return
	}

	// 锁序严格 opMu -> qcMu，与 handleQCRun 双向互斥防并发竞态
	s.opMu.Lock()
	defer s.opMu.Unlock()
	defer s.invalidateCertCache()

	s.qcMu.Lock()
	if s.qcRunning {
		s.qcMu.Unlock()
		writeError(w, http.StatusConflict, "qc_running", "整机快检正在执行中，请等待完成后再出货收尾")
		return
	}
	if s.finishing {
		s.qcMu.Unlock()
		writeError(w, http.StatusConflict, "finish_running", "出货收尾正在执行或已完成，请勿重复提交")
		return
	}
	s.finishing = true
	s.qcMu.Unlock()

	finishSucceeded := false
	defer func() {
		if !finishSucceeded {
			s.qcMu.Lock()
			s.finishing = false
			s.qcMu.Unlock()
		}
	}()

	ctx, cancel := s.writeContext()
	defer cancel()
	curStage, curSN, err := s.CheckAllowed(ctx)
	if err != nil {
		writeCheckAllowedError(w, err)
		return
	}
	if req.ExpectedStage != curStage || curStage != "aging-pass" {
		writeError(w, http.StatusConflict, "stage_mismatch",
			fmt.Sprintf("出货收尾仅允许在 aging-pass 执行，当前阶段为 %q（预期 %q）", curStage, req.ExpectedStage))
		return
	}
	// 板端统一整机快检硬门禁（覆盖开机 cmd_auto 运行 qc 与跨仓直调 finish 的场景）
	qc := s.collectQCStatus(curSN)
	if qc.State == "running" {
		writeError(w, http.StatusConflict, "qc_running", "整机快检正在执行中，请等待完成后再出货收尾")
		return
	}
	if !qc.Passed || !qc.SNMatch || s.readTrimmed(DefaultQCFailFile) != "" {
		writeError(w, http.StatusUnprocessableEntity, "qc_not_passed",
			fmt.Sprintf("板端整机快检未通过或 SN 不匹配（state=%q passed=%v sn_match=%v），禁止出货收尾", qc.State, qc.Passed, qc.SNMatch))
		return
	}
	prof := s.detectProfile(ctx)
	if prof.OSFamily == "ipc-os" && !req.QCConfirmed {
		writeError(w, http.StatusBadRequest, "qc_required", "ipc-os 出货前必须先确认 factory-qc 感官复检通过")
		return
	}

	// 显式传 --no-poweroff，先确保完整回传 HTTP 200 JSON 响应再异步退出并按 action 关机/重启
	if out, stderr, err := s.exec.Run(ctx, s.ctlBin, "finish", "--no-poweroff"); err != nil {
		writeError(w, http.StatusUnprocessableEntity, "finish_failed", firstNonEmpty(stderr, out, err.Error()))
		return
	}
	finishSucceeded = true

	writeJSON(w, http.StatusOK, proto.FinishResponse{
		OK:     true,
		Stage:  "shipped",
		Action: action,
	})
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	if s.onFinish != nil {
		go s.onFinish(action)
	}
}

func (s *Server) handleQCRun(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "仅支持 POST")
		return
	}
	var req proto.QCRunRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "请求 JSON 无效")
		return
	}
	if req.BootNonce != s.bootNonce {
		writeError(w, http.StatusConflict, "boot_nonce_mismatch", "boot_nonce 不匹配（可能已换板或重启），请刷新后重试")
		return
	}

	s.qcMu.Lock()
	if s.qcRunning {
		s.qcMu.Unlock()
		writeError(w, http.StatusConflict, "qc_running", "整机快检正在执行中，请勿重复触发")
		return
	}
	if s.finishing {
		s.qcMu.Unlock()
		writeError(w, http.StatusConflict, "finish_running", "出货收尾正在执行或已完成，禁止触发快检")
		return
	}
	s.qcRunning = true
	s.qcMu.Unlock()

	releaseQC := func() {
		s.qcMu.Lock()
		s.qcRunning = false
		s.qcMu.Unlock()
	}

	ctx, cancel := s.writeContext()
	defer cancel()
	curStage, curSN, err := s.CheckAllowed(ctx)
	if err != nil {
		releaseQC()
		writeCheckAllowedError(w, err)
		return
	}
	if req.ExpectedStage != curStage || curStage != "aging-pass" {
		releaseQC()
		writeError(w, http.StatusConflict, "stage_mismatch",
			fmt.Sprintf("整机快检仅允许在 aging-pass 执行，当前阶段为 %q（预期 %q）", curStage, req.ExpectedStage))
		return
	}
	prof := s.detectProfile(ctx)
	s.markPCAttached()

	s.qcWG.Add(1)
	go func() {
		defer s.qcWG.Done()
		defer func() {
			releaseQC()
			s.invalidateCertCache()
		}()
		runCtx, runCancel := context.WithTimeout(context.Background(), s.qcRunTimeout(prof))
		defer runCancel()
		if out, stderr, err := s.exec.Run(runCtx, s.ctlBin, "qc", "--no-finish"); err != nil {
			log.Printf("factory-ctl qc --no-finish 执行失败: %v (%s)", err, firstNonEmpty(stderr, out))
			failState := "fail"
			if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
				failState = "timeout"
			}
			s.fallbackQCReportIfStillRunning(prof.Board, curSN, failState, firstNonEmpty(stderr, out, err.Error()))
		}
	}()

	writeJSON(w, http.StatusAccepted, proto.QCRunResponse{
		OK:      true,
		State:   "running",
		Started: true,
		Message: "整机快检已启动",
	})
}

// fallbackQCReportIfStillRunning 在后台 factory-ctl qc 异常退出或超时后兜底覆写滞留在 running 态的 qc.json。
func (s *Server) fallbackQCReportIfStillRunning(boardName, sn, failState, reason string) {
	if s.qcReportFile == "" {
		return
	}
	type qcReportDoc struct {
		SchemaVersion int            `json:"schema_version"`
		Board         string         `json:"board"`
		SN            string         `json:"sn"`
		State         string         `json:"state"`
		ElapsedMs     int64          `json:"elapsed_ms"`
		UpdatedAt     string         `json:"updated_at"`
		Items         []proto.QCItem `json:"items"`
	}
	var doc qcReportDoc
	raw, err := os.ReadFile(s.qcReportFile)
	if err == nil && len(bytes.TrimSpace(raw)) > 0 {
		if jerr := json.Unmarshal(raw, &doc); jerr == nil {
			st := strings.ToLower(strings.TrimSpace(doc.State))
			if st != "" && st != "running" {
				return
			}
		}
	}
	if doc.SchemaVersion == 0 {
		doc.SchemaVersion = 1
	}
	if doc.Board == "" {
		doc.Board = boardName
	}
	if doc.SN == "" {
		doc.SN = sn
	}
	doc.State = failState
	doc.UpdatedAt = s.nowFn().UTC().Format(time.RFC3339)
	if len(doc.Items) == 0 && reason != "" {
		doc.Items = []proto.QCItem{{Name: "qc", Status: "fail", Detail: reason}}
	}
	payload, err := json.Marshal(doc)
	if err != nil {
		return
	}
	payload = append(payload, '\n')
	dir := filepath.Dir(s.qcReportFile)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".qc.json.tmp.*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, s.qcReportFile); err != nil {
		_ = os.Remove(tmpPath)
	}
}

func writeCheckAllowedError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrShippedBlocked) {
		writeError(w, http.StatusForbidden, "shipped", err.Error())
		return
	}
	writeError(w, http.StatusInternalServerError, "stage_read_failed", err.Error())
}

func (s *Server) detectProfile(ctx context.Context) board.Profile {
	raw := s.readTrimmed(DefaultBoardFile)
	if raw != "" {
		return board.DetectProfile(raw)
	}
	resOut, _, _ := s.exec.Run(ctx, s.ctlBin, "result")
	summary := board.ParseResult(resOut)
	return board.DetectProfile(summary.Board)
}

func (s *Server) readTrimmed(path string) string {
	b, err := s.readFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.ReplaceAll(string(b), "\x00", ""))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, proto.ErrorResponse{OK: false, Code: code, Message: msg})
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
