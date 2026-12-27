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
	"factory-pc/internal/factoryctl"
	"factory-pc/internal/proto"
)

const (
	DefaultFactoryCtlBin  = "/usr/local/sbin/factory-ctl"
	DefaultBoardFile      = "/etc/nvr/board"
	DefaultDTSerialFile   = "/proc/device-tree/serial-number"
	DefaultAgingFailFile  = "/userdata/.factory-ctl-aging-fail.json"
	DefaultAgingJSONFile  = "/userdata/.factory-ctl-aging.json"
	DefaultPCAttachedFile = "/run/factory-ctl/pc-attached"

	defaultWriteTimeout    = 60 * time.Second
	certVerifyCacheTTL     = 60 * time.Second
	certVerifyFailCacheTTL = 10 * time.Second
	nicSpeedCacheTTL       = 30 * time.Second
)

// ErrShippedBlocked 表示设备已出货（或老开发板“空 stage + 非空 SN”），硬锁禁止启动或提供服务。
var ErrShippedBlocked = errors.New("device is shipped or already provisioned without factory stage; refusing to run factory-agent")

// Executor 抽象受限子命令执行，真实实现严格使用 exec.CommandContext 固定参数数组，绝不拼 shell。
type Executor interface {
	Run(ctx context.Context, name string, args ...string) (stdout, stderr string, err error)
}

// OSExecutor 使用独立进程组执行受限二进制并在超时时 SIGTERM -> 5s -> SIGKILL 回收整组。
type OSExecutor struct{}

func (OSExecutor) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	return factoryctl.RunCommandWithPgid(ctx, name, args...)
}

// Options 配置板端 factory-agent。
// 生产态传入 Controller 与 internal/factoryctl 进程内直接协作；单测可传入 Controller 或 mock Exec/Capabilities。
type Options struct {
	Controller     *factoryctl.Controller
	FactoryCtlBin  string
	FactoryKey     string
	Exec           Executor
	ReadFile       func(path string) ([]byte, error)
	ReadBootID     func() string
	Board          string
	OSFamily       string
	Capabilities   *proto.Capabilities
	PCAttachedFile string
	QCReportFile   string
	QCPassFile     string
	QCFailFile     string
	QCLockFile     string
	Now            func() time.Time
	WriteTimeout   time.Duration       // 写接口独立超时（默认 60s，脱离 HTTP 请求上下文）
	OnFinish       func(action string) // 写完 HTTP 200 响应后异步触发退出与关机/重启
}

type nicSpeedCacheEntry struct {
	carrier   bool
	speedMbps int
	cachedAt  time.Time
}

// Server 为板端受限产测代理（6 个固定 HTTP 白名单接口，进程内直接协作 internal/factoryctl）。
type Server struct {
	ctrl           *factoryctl.Controller
	ctlBin         string
	factoryKey     string
	bootNonce      string
	exec           Executor
	readFile       func(path string) ([]byte, error)
	readBootID     func() string
	staticBoard    string
	staticOSFamily string
	staticCaps     *proto.Capabilities
	nowFn          func() time.Time
	writeTimeout   time.Duration
	onFinish       func(action string)
	pcAttachedFile string
	qcReportFile   string
	qcPassFile     string
	qcFailFile     string
	qcLockFile     string
	agingProgFile  string
	agingJSONFile  string
	agingFailFile  string
	pcAttachedMu   sync.Mutex

	opMu sync.Mutex // 串行化写号/发证/收尾等写操作（锁序严格 opMu -> qcMu）

	qcMu      sync.Mutex // 防止 POST /api/v1/qc/run 与 POST /api/v1/finish 双向并发竞态
	qcRunning bool
	finishing bool
	qcWG      sync.WaitGroup

	certCacheMu       sync.Mutex
	certCacheGen      uint64
	certCacheValid    bool
	certCacheSN       string
	certCacheVerified bool
	certCacheNote     string
	certCacheAt       time.Time

	nicSpeedMu    sync.Mutex
	nicSpeedCache map[string]nicSpeedCacheEntry
}

func (s *Server) invalidateCertCache() {
	s.certCacheMu.Lock()
	s.certCacheGen++
	s.certCacheValid = false
	s.certCacheSN = ""
	s.certCacheVerified = false
	s.certCacheNote = ""
	s.certCacheAt = time.Time{}
	s.certCacheMu.Unlock()
}

// verifyCertCached 缓存证书校验结果：成功缓存 60s，失败缓存 10s，并带代际号防并发读回写过期结果。
func (s *Server) verifyCertCached(ctx context.Context, sn string) (bool, string) {
	now := s.nowFn()
	s.certCacheMu.Lock()
	if s.certCacheValid && s.certCacheSN == sn {
		ttl := certVerifyFailCacheTTL
		if s.certCacheVerified {
			ttl = certVerifyCacheTTL
		}
		if now.Sub(s.certCacheAt) < ttl {
			ok, note := s.certCacheVerified, s.certCacheNote
			s.certCacheMu.Unlock()
			return ok, note
		}
	}
	gen := s.certCacheGen
	s.certCacheMu.Unlock()

	var verified bool
	var note string
	if s.ctrl != nil {
		out, verr := s.ctrl.CertVerify(ctx, sn)
		if verr == nil {
			verified = true
			note = firstNonEmpty(out, "证书与 OP-TEE 私钥校验通过")
		} else {
			verified = false
			note = verr.Error()
		}
	} else {
		out, serr, verr := s.exec.Run(ctx, s.ctlBin, "cert-verify", sn)
		if verr == nil {
			verified = true
			note = firstNonEmpty(out, "证书与 OP-TEE 私钥校验通过")
		} else {
			verified = false
			note = firstNonEmpty(serr, out, verr.Error())
		}
	}

	s.certCacheMu.Lock()
	if s.certCacheGen == gen {
		s.certCacheValid = true
		s.certCacheSN = sn
		s.certCacheVerified = verified
		s.certCacheNote = note
		s.certCacheAt = s.nowFn()
	}
	s.certCacheMu.Unlock()
	return verified, note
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
	qcPass := strings.TrimSpace(opts.QCPassFile)
	qcFail := strings.TrimSpace(opts.QCFailFile)
	qcLock := strings.TrimSpace(opts.QCLockFile)
	agingProg := DefaultAgingProgressFile
	agingJSON := DefaultAgingJSONFile
	agingFail := DefaultAgingFailFile

	if opts.Controller != nil {
		if pcAttached == "" {
			pcAttached = opts.Controller.Paths.PCAttachedFile()
		}
		if qcReport == "" {
			qcReport = opts.Controller.Paths.QCReportFile()
		}
		if qcPass == "" {
			qcPass = opts.Controller.Paths.QCPassFile()
		}
		if qcFail == "" {
			qcFail = opts.Controller.Paths.QCFailFile()
		}
		if qcLock == "" {
			qcLock = opts.Controller.Paths.QCLockFile()
		}
		agingProg = opts.Controller.Paths.AgingProgressFile()
		agingJSON = opts.Controller.Paths.AgingResultFile()
		agingFail = opts.Controller.Paths.AgingFailFile()
	}

	if rf == nil {
		rf = os.ReadFile
		if pcAttached == "" {
			pcAttached = DefaultPCAttachedFile
		}
		if qcReport == "" {
			qcReport = DefaultQCReportFile
		}
	}
	if qcReport == "" {
		qcReport = DefaultQCReportFile
	}
	if qcPass == "" {
		qcPass = DefaultQCPassFile
	}
	if qcFail == "" {
		qcFail = DefaultQCFailFile
	}
	nf := opts.Now
	if nf == nil {
		nf = time.Now
	}
	wt := opts.WriteTimeout
	if wt <= 0 {
		wt = defaultWriteTimeout
	}
	var capsCopy *proto.Capabilities
	if opts.Capabilities != nil {
		c := *opts.Capabilities
		capsCopy = &c
	}
	return &Server{
		ctrl:           opts.Controller,
		ctlBin:         bin,
		factoryKey:     strings.TrimSpace(opts.FactoryKey),
		bootNonce:      hex.EncodeToString(nonceBytes[:]),
		exec:           ex,
		readFile:       rf,
		readBootID:     opts.ReadBootID,
		staticBoard:    strings.TrimSpace(opts.Board),
		staticOSFamily: strings.TrimSpace(opts.OSFamily),
		staticCaps:     capsCopy,
		nowFn:          nf,
		writeTimeout:   wt,
		onFinish:       opts.OnFinish,
		pcAttachedFile: pcAttached,
		qcReportFile:   qcReport,
		qcPassFile:     qcPass,
		qcFailFile:     qcFail,
		qcLockFile:     qcLock,
		agingProgFile:  agingProg,
		agingJSONFile:  agingJSON,
		agingFailFile:  agingFail,
		nicSpeedCache:  make(map[string]nicSpeedCacheEntry),
	}, nil
}

func (s *Server) writeContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), s.writeTimeout)
}

func (s *Server) currentBootID() string {
	if s.readBootID != nil {
		return strings.TrimSpace(s.readBootID())
	}
	if s.ctrl != nil {
		return s.ctrl.ReadBootID()
	}
	return s.readTrimmed("/proc/sys/kernel/random/boot_id")
}

func (s *Server) boardProfileAndCaps() (board.Profile, proto.Capabilities) {
	if s.ctrl != nil && s.ctrl.Cfg != nil {
		caps := s.ctrl.Cfg.Capabilities.ToProto()
		prof := s.ctrl.Profile()
		return prof, caps
	}
	bName := s.staticBoard
	if bName == "" {
		bName = s.readTrimmed(DefaultBoardFile)
	}
	osFam := s.staticOSFamily
	if osFam == "" {
		osFam = "nvr-os"
	}
	caps := proto.Capabilities{
		MACCount:     2,
		QCTimeoutSec: 90,
	}
	if s.staticCaps != nil {
		caps = *s.staticCaps
	}
	if caps.MACCount <= 0 {
		caps.MACCount = 2
	}
	if caps.QCTimeoutSec <= 0 {
		caps.QCTimeoutSec = 90
	}
	return board.ProfileFromCapabilities(bName, osFam, caps.MACCount, caps.SNPrefix), caps
}

func (s *Server) qcRunTimeout(caps proto.Capabilities) time.Duration {
	if s.writeTimeout != defaultWriteTimeout {
		return s.writeTimeout
	}
	if caps.QCTimeoutSec > 0 {
		return time.Duration(caps.QCTimeoutSec) * time.Second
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
	if s.ctrl != nil {
		vinfo, err := s.ctrl.GetStage(ctx)
		if err != nil {
			return board.StageInfo{}, fmt.Errorf("读取厂商区 stage 失败: %w", err)
		}
		return board.StageInfo{
			Stage: vinfo.Stage,
			SN:    vinfo.SN,
			MAC1:  vinfo.MAC1,
			MAC2:  vinfo.MAC2,
		}, nil
	}
	stageOut, stderr, err := s.exec.Run(ctx, s.ctlBin, "stage")
	if err != nil {
		return board.StageInfo{}, fmt.Errorf("读取 factory-ctl stage 失败: %v %s", err, strings.TrimSpace(stderr))
	}
	return board.ParseStageInfo(stageOut), nil
}

func (s *Server) readSummary(ctx context.Context) board.TestSummary {
	if s.ctrl != nil {
		return s.ctrl.ReadSummary()
	}
	resOut, _, _ := s.exec.Run(ctx, s.ctlBin, "result")
	return board.ParseResult(resOut)
}

// Handler 返回仅包含白名单 HTTP 路由的处理器。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(proto.PathStatus, s.withKey(s.handleStatus))
	mux.HandleFunc(proto.PathSyncTime, s.withKey(s.handleSyncTime))
	mux.HandleFunc(proto.PathProvisionCSR, s.withKey(s.handleProvisionCSR))
	mux.HandleFunc(proto.PathCertInstall, s.withKey(s.handleCertInstall))
	mux.HandleFunc(proto.PathFinish, s.withKey(s.handleFinish))
	mux.HandleFunc(proto.PathQCRun, s.withKey(s.handleQCRun))
	mux.HandleFunc(proto.PathAgingReset, s.withKey(s.handleAgingReset))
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

	prof, caps := s.boardProfileAndCaps()
	summary := s.readSummary(ctx)
	if sn == "" && summary.SN != "" {
		sn = summary.SN
	}
	bootID := s.currentBootID()

	aging, agingFailSummary := s.collectAgingStatus(stage)

	resp := proto.StatusResponse{
		OK:           true,
		OSFamily:     prof.OSFamily,
		Board:        prof.Board,
		MACCount:     caps.MACCount,
		Capabilities: caps,
		BootID:       bootID,
		Stage:        stage,
		SN:           sn,
		MAC1:         info.MAC1,
		MAC2:         info.MAC2,
		BootNonce:    s.bootNonce,
		UTCTime:      s.nowFn().UTC().Format(time.RFC3339),
		Device:       s.collectDeviceInfo(ctx),
		FullPass:     summary.FullPass,
		Overall:      summary.Status,
		Items:        summary.Items,
		Aging:        aging,
		QC:           s.collectQCStatus(sn, bootID),
		QCRequired:   caps.ManualQCConfirm,
		QCFail:       s.readQCFailSummary(),
		RecentLog:    s.readRecentLog(),
	}

	switch stage {
	case "pcba-pass", "aging-pass":
		if sn != "" {
			resp.CertVerified, resp.CertNote = s.verifyCertCached(ctx, sn)
		}
		if stage == "pcba-pass" {
			resp.AgingFail = agingFailSummary
		}
		if stage == "aging-pass" {
			resp.AgingSummary = s.readTrimmed(s.agingJSONFile)
		}
	case "aging":
		resp.AgingFail = agingFailSummary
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
	// aging-pass 阶段禁止 hwclock -w，防止覆盖死电池 rtc0 现场绕过 qc rtc 检验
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
	s.invalidateCertCache()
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

	prof, _ := s.boardProfileAndCaps()
	sn := strings.ToUpper(strings.TrimSpace(req.SN))
	mac1 := strings.ToLower(strings.TrimSpace(req.MAC1))
	mac2 := strings.ToLower(strings.TrimSpace(req.MAC2))

	provisioned := false
	switch curStage {
	case "", "pcba":
		if err := board.ValidateIdentity(prof, sn, mac1, mac2); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_identity", err.Error())
			return
		}
		if curSN != "" {
			if !strings.EqualFold(curSN, sn) {
				writeError(w, http.StatusConflict, "sn_mismatch",
					fmt.Sprintf("主板已写入 SN=%s，拒绝覆盖为不同 SN=%s", curSN, sn))
				return
			}
			if info.MAC1 == "" || info.MAC1 != mac1 {
				writeError(w, http.StatusConflict, "mac_mismatch",
					fmt.Sprintf("主板已写 MAC1=%q 与本次提交 %q 不一致或缺失，禁止跳过写号", info.MAC1, mac1))
				return
			}
			if prof.MACCount >= 2 && (info.MAC2 == "" || info.MAC2 != mac2) {
				writeError(w, http.StatusConflict, "mac_mismatch",
					fmt.Sprintf("主板已写 MAC2=%q 与本次提交 %q 不一致或缺失，禁止跳过写号", info.MAC2, mac2))
				return
			}
		} else {
			if s.ctrl != nil {
				pres, perr := s.ctrl.Provision(ctx, factoryctl.ProvisionOptions{
					DeferPass: true,
					SN:        sn,
					MAC1:      mac1,
					MAC2:      mac2,
				})
				if perr != nil {
					if errors.Is(perr, factoryctl.ErrLockBusy) {
						writeError(w, http.StatusConflict, "provision_busy", perr.Error())
						return
					}
					writeError(w, http.StatusUnprocessableEntity, "provision_failed", perr.Error())
					return
				}
				provisioned = pres.Provisioned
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
		}
	case "pcba-pass":
		ag, agFail := s.collectAgingStatus(curStage)
		if ag.Status == "running" || ag.Status == "fail" || agFail != "" {
			writeError(w, http.StatusConflict, "aging_active_or_failed", "主板处于老化中或老化失败态，禁止执行补签")
			return
		}
		if sn == "" || curSN == "" || !strings.EqualFold(curSN, sn) {
			writeError(w, http.StatusConflict, "sn_mismatch",
				fmt.Sprintf("补签 SN=%q 与主板 SN=%q 不一致", sn, curSN))
			return
		}
		if ok, _ := s.verifyCertCached(ctx, sn); ok {
			writeError(w, http.StatusConflict, "cert_already_valid", "设备证书已存在且校验通过，无需重复补签")
			return
		}
	default:
		writeError(w, http.StatusConflict, "invalid_stage",
			fmt.Sprintf("当前阶段 %q 不允许执行写号或生成 CSR", curStage))
		return
	}

	var csrOut string
	if s.ctrl != nil {
		out, cerr := s.ctrl.CSR(ctx, sn, mac1)
		if cerr != nil {
			writeError(w, http.StatusInternalServerError, "csr_failed", cerr.Error())
			return
		}
		csrOut = out
	} else {
		csrArgs := []string{"csr", sn}
		if mac1 != "" {
			csrArgs = append(csrArgs, mac1)
		}
		out, csrErr, err := s.exec.Run(ctx, s.ctlBin, csrArgs...)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "csr_failed", firstNonEmpty(csrErr, out, err.Error()))
			return
		}
		csrOut = out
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
	sn := strings.ToUpper(strings.TrimSpace(req.SN))
	if sn == "" || strings.TrimSpace(req.CertificatePEM) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "缺少 sn 或 certificate_pem")
		return
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.invalidateCertCache()
	defer s.invalidateCertCache()

	ctx, cancel := s.writeContext()
	defer cancel()
	curStage, curSN, err := s.CheckAllowed(ctx)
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
	// 强校主板已烧 SN 与灌证请求 SN 一致（防错灌证书给空板或错误 SN）
	if curSN == "" || !strings.EqualFold(curSN, sn) {
		writeError(w, http.StatusConflict, "sn_mismatch",
			fmt.Sprintf("主板当前 SN=%q 与待灌证书 SN=%q 不一致，禁止灌入证书", curSN, sn))
		return
	}
	if curStage == "pcba-pass" {
		ag, agFail := s.collectAgingStatus(curStage)
		if ag.Status == "running" || ag.Status == "fail" || agFail != "" {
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

	if s.ctrl != nil {
		if err := s.ctrl.CertInstall(ctx, certPath, caPath, sn); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "cert_install_failed", err.Error())
			return
		}
		if _, err := s.ctrl.CertVerify(ctx, sn); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "cert_verify_failed", err.Error())
			return
		}
		nextStage := curStage
		if curStage == "pcba" {
			if err := s.ctrl.Vendor.WriteStage(ctx, "pcba-pass"); err != nil {
				writeError(w, http.StatusInternalServerError, "stage_set_failed", err.Error())
				return
			}
			nextStage = "pcba-pass"
		}
		writeJSON(w, http.StatusOK, proto.CertInstallResponse{
			OK:       true,
			Verified: true,
			Stage:    nextStage,
		})
		return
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

	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.invalidateCertCache()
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

	bootID := s.currentBootID()
	qc := s.collectQCStatus(curSN, bootID)
	if qc.State == "running" {
		writeError(w, http.StatusConflict, "qc_running", "整机快检正在执行中，请等待完成后再出货收尾")
		return
	}
	if !qc.Passed || !qc.SNMatch || (bootID != "" && !qc.BootMatch) || s.readQCFailSummary() != "" {
		writeError(w, http.StatusUnprocessableEntity, "qc_not_passed",
			fmt.Sprintf("板端整机快检未通过或 SN/boot_id 不匹配（state=%q passed=%v sn_match=%v boot_match=%v），禁止出货收尾",
				qc.State, qc.Passed, qc.SNMatch, qc.BootMatch))
		return
	}
	_, caps := s.boardProfileAndCaps()
	if caps.ManualQCConfirm && !req.QCConfirmed {
		writeError(w, http.StatusUnprocessableEntity, "qc_required", "该板型要求出货前先确认整机感官复检通过（qc_confirmed=true）")
		return
	}

	if s.ctrl != nil {
		if err := s.ctrl.Finish(ctx, factoryctl.FinishOptions{
			Action:        "none",
			SkipAgentStop: true,
		}); err != nil {
			if errors.Is(err, factoryctl.ErrLockBusy) {
				writeError(w, http.StatusConflict, "qc_running", err.Error())
				return
			}
			writeError(w, http.StatusUnprocessableEntity, "finish_failed", err.Error())
			return
		}
	} else {
		if out, stderr, err := s.exec.Run(ctx, s.ctlBin, "finish", "--no-poweroff"); err != nil {
			writeError(w, http.StatusUnprocessableEntity, "finish_failed", firstNonEmpty(stderr, out, err.Error()))
			return
		}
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
	// 若使用进程内 Controller，先非阻塞探查外部是否已占 qc.lock（如开机 factory-ctl auto 正在跑 QC）
	if s.ctrl != nil {
		probeLock, lerr := factoryctl.AcquireLock(s.ctrl.Paths.QCLockFile())
		if lerr != nil {
			s.qcMu.Unlock()
			writeError(w, http.StatusConflict, "qc_running", "整机快检锁已被占用（可能正在开机自检），请稍后重试")
			return
		}
		probeLock.Release()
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
	prof, caps := s.boardProfileAndCaps()
	s.markPCAttached()

	s.qcWG.Add(1)
	go func() {
		defer s.qcWG.Done()
		defer func() {
			releaseQC()
			s.invalidateCertCache()
		}()
		runCtx, runCancel := context.WithTimeout(context.Background(), s.qcRunTimeout(caps))
		defer runCancel()

		if s.ctrl != nil {
			if err := s.ctrl.RunQC(runCtx, false); err != nil {
				// 占锁冲突绝不覆写正在运行的 qc.json
				if errors.Is(err, factoryctl.ErrLockBusy) {
					log.Printf("factoryctl.RunQC 锁冲突，保持原 qc.json 不动: %v", err)
					return
				}
				log.Printf("factoryctl.RunQC 执行失败: %v", err)
				failState := "fail"
				if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
					failState = "timeout"
				}
				s.fallbackQCReportIfStillRunning(prof.Board, curSN, failState, err.Error())
			}
			return
		}

		if out, stderr, err := s.exec.Run(runCtx, s.ctlBin, "qc", "--no-finish"); err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == factoryctl.ExitLockBusy {
				log.Printf("factory-ctl qc 返回锁冲突(11)，保持原 qc.json 不动")
				return
			}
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

func (s *Server) handleAgingReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "仅支持 POST")
		return
	}
	var req proto.AgingResetRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "请求 JSON 无效")
		return
	}
	if req.BootNonce != s.bootNonce {
		writeError(w, http.StatusConflict, "boot_nonce_mismatch", "boot_nonce 不匹配（可能已换板或重启），请刷新后重试")
		return
	}

	s.opMu.Lock()
	defer s.opMu.Unlock()

	s.qcMu.Lock()
	if s.qcRunning {
		s.qcMu.Unlock()
		writeError(w, http.StatusConflict, "qc_running", "整机快检正在执行中，禁止解锁老化")
		return
	}
	if s.finishing {
		s.qcMu.Unlock()
		writeError(w, http.StatusConflict, "finish_running", "出货收尾或重启流程正在执行，禁止解锁老化")
		return
	}
	if req.Reboot {
		s.finishing = true
	}
	s.qcMu.Unlock()

	resetSucceeded := false
	defer func() {
		if req.Reboot && !resetSucceeded {
			s.qcMu.Lock()
			s.finishing = false
			s.qcMu.Unlock()
		}
	}()

	ctx, cancel := s.writeContext()
	defer cancel()
	curStage, _, err := s.CheckAllowed(ctx)
	if err != nil {
		writeCheckAllowedError(w, err)
		return
	}
	if curStage != "pcba-pass" || (req.ExpectedStage != "" && req.ExpectedStage != curStage) {
		writeError(w, http.StatusConflict, "stage_mismatch",
			fmt.Sprintf("老化解锁仅允许在 pcba-pass 失败态执行，当前阶段为 %q（预期 %q）", curStage, req.ExpectedStage))
		return
	}

	// 进程内 Controller 场景下非阻塞探查并持有 aging.lock，防止并发破坏正在运行的老化进程
	if s.ctrl != nil {
		agingLock, lerr := factoryctl.AcquireLock(s.ctrl.Paths.AgingLockFile())
		if lerr != nil {
			writeError(w, http.StatusConflict, "aging_running", "老化进程锁已被占用，主板正在执行老化，禁止解锁重跑")
			return
		}
		defer agingLock.Release()
	}

	ag, failSummary := s.collectAgingStatus(curStage)
	failFileRaw := s.readTrimmed(s.agingFailFile)
	if ag.Status == "running" {
		writeError(w, http.StatusConflict, "aging_running", "主板老化正在正常运行中，禁止解锁重跑")
		return
	}
	if failFileRaw == "" && ag.Status != "fail" && failSummary == "" {
		writeError(w, http.StatusConflict, "aging_not_failed", "主板当前无老化失败记录，无需解锁重跑")
		return
	}
	clearedReason := firstNonEmpty(ag.FailReason, failSummary)

	if s.ctrl != nil {
		if err := s.ctrl.SetStage(ctx, "pcba-pass"); err != nil {
			writeError(w, http.StatusInternalServerError, "aging_reset_failed", err.Error())
			return
		}
	} else {
		if out, stderr, err := s.exec.Run(ctx, s.ctlBin, "stage", "set", "pcba-pass"); err != nil {
			writeError(w, http.StatusInternalServerError, "aging_reset_failed", firstNonEmpty(stderr, out, err.Error()))
			return
		}
	}
	resetSucceeded = true

	action := "none"
	if req.Reboot {
		action = "reboot"
	}
	writeJSON(w, http.StatusOK, proto.AgingResetResponse{
		OK:            true,
		Stage:         "pcba-pass",
		Action:        action,
		ClearedReason: clearedReason,
	})
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	if action == "reboot" && s.onFinish != nil {
		go s.onFinish("reboot")
	}
}

// fallbackQCReportIfStillRunning 在后台 QC 异常退出或超时后兜底覆写滞留在 running 态的 qc.json。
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
	_ = factoryctl.AtomicWriteFile(s.qcReportFile, append(payload, '\n'), 0o644)
}

func writeCheckAllowedError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrShippedBlocked) {
		writeError(w, http.StatusForbidden, "shipped", err.Error())
		return
	}
	writeError(w, http.StatusInternalServerError, "stage_read_failed", err.Error())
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
