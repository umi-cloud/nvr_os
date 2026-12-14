package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"factory-pc/internal/agentclient"
	"factory-pc/internal/board"
	"factory-pc/internal/config"
	"factory-pc/internal/pool"
	"factory-pc/internal/workflow"
)

//go:embed static/*
var staticFS embed.FS

// Server 提供本地回环 Web 大屏与 HTTP JSON 接口，支持单板操作与多板老化架并发监控（零 SSH）。
type Server struct {
	Cfg        config.Config
	Engine     *workflow.Engine
	Pool       *pool.Store // 可选本地持久化 SN/MAC 号池（支持 CSV 导入、断点续传与防重号）
	OnShutdown func()      // 可选优雅退出回调（网页点击“退出工装”时触发，供无黑窗 GUI 模式使用）

	mu          sync.RWMutex
	token       string // 仅驻留内存，绝不回传明文或落盘
	operator    string
	targetIP    string
	selectedIP  string
	discovered  []string
	boards      map[string]workflow.BoardSnapshot
	snapshot    workflow.BoardSnapshot
	busy        bool
	lastMessage string
	lastError   string
	lastResult  *workflow.ProvisionResult
}

// NewServer 初始化本地 Web 服务。
func NewServer(cfg config.Config, engine *workflow.Engine) *Server {
	return &Server{
		Cfg:      cfg,
		Engine:   engine,
		token:    strings.TrimSpace(cfg.FactoryToken),
		operator: strings.TrimSpace(cfg.Operator),
		targetIP: strings.TrimSpace(cfg.TargetIP),
		boards:   make(map[string]workflow.BoardSnapshot),
	}
}

// StartPolling 启动后台轮询，自动发现并并发刷新全部在线主板状态。
func (s *Server) StartPolling(ctx context.Context) {
	interval := time.Duration(s.Cfg.PollInterval) * time.Second
	if interval <= 0 {
		interval = 2 * time.Second
	}
	go func() {
		s.pollOnce(ctx)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.pollOnce(ctx)
			}
		}
	}()
}

func (s *Server) pollOnce(ctx context.Context) {
	s.mu.RLock()
	busy := s.busy
	curTarget := s.targetIP
	curSel := s.selectedIP
	s.mu.RUnlock()
	if busy {
		return
	}

	pollCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	ips, err := agentclient.Discover(pollCtx, curTarget, s.Cfg.ScanCIDRs, s.Cfg.AgentPort, s.Cfg.FactoryKey)
	if err != nil {
		s.mu.Lock()
		s.discovered = nil
		s.boards = make(map[string]workflow.BoardSnapshot)
		s.snapshot = workflow.BoardSnapshot{Connected: false, Error: err.Error(), UpdatedAtUTC: time.Now().UTC().Format(time.RFC3339)}
		s.mu.Unlock()
		return
	}
	if len(ips) == 0 {
		s.mu.Lock()
		s.discovered = nil
		s.boards = make(map[string]workflow.BoardSnapshot)
		s.snapshot = workflow.BoardSnapshot{Connected: false, Error: "等待主板接入（未发现运行 factory-agent 的设备）", UpdatedAtUTC: time.Now().UTC().Format(time.RFC3339)}
		s.mu.Unlock()
		return
	}

	// 并发拉取全部发现设备的状态（支持老化架一屏盯多台）
	nextBoards := make(map[string]workflow.BoardSnapshot, len(ips))
	var bmu sync.Mutex
	var wg sync.WaitGroup
	for _, ip := range ips {
		ip := ip
		wg.Add(1)
		go func() {
			defer wg.Done()
			snap, _ := s.Engine.Inspect(pollCtx, ip)
			bmu.Lock()
			nextBoards[ip] = snap
			bmu.Unlock()
		}()
	}
	wg.Wait()

	selected := curSel
	var activeSnap workflow.BoardSnapshot
	if selected == "" {
		selected = ips[0]
		activeSnap = nextBoards[selected]
	} else if b, ok := nextBoards[selected]; ok {
		activeSnap = b
	} else {
		// #2：当前选中板离线时不静默切到列表首板，防止操作员误对其他板提交写操作
		activeSnap = workflow.BoardSnapshot{
			IP:           selected,
			Connected:    false,
			Error:        "当前选中主板（" + selected + "）已离线，请确认接线或在上方列表切换目标板",
			UpdatedAtUTC: time.Now().UTC().Format(time.RFC3339),
		}
	}

	s.mu.Lock()
	s.discovered = ips
	s.boards = nextBoards
	s.selectedIP = selected
	s.snapshot = activeSnap
	s.mu.Unlock()
}

// Handler 返回 HTTP 路由处理器。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(staticFS, "static")
	mux.Handle("/", http.FileServer(http.FS(sub)))
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/session", s.handleSession)
	mux.HandleFunc("/api/select", s.handleSelect)
	mux.HandleFunc("/api/report", s.handleReport)
	mux.HandleFunc("/api/parse-barcode", s.handleParseBarcode)
	mux.HandleFunc("/api/provision", s.handleProvision)
	mux.HandleFunc("/api/resign", s.handleResign)
	mux.HandleFunc("/api/finish", s.handleFinish)
	mux.HandleFunc("/api/refresh", s.handleRefresh)
	mux.HandleFunc("/api/shutdown", s.handleShutdown)
	mux.HandleFunc("/api/pool/import", s.handlePoolImport)
	mux.HandleFunc("/api/pool/skip", s.handlePoolSkip)
	mux.HandleFunc("/api/pool/release", s.handlePoolRelease)
	mux.HandleFunc("/api/pool/clear", s.handlePoolClear)
	mux.HandleFunc("/api/pool/export", s.handlePoolExport)
	return mux
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	s.mu.RLock()
	busy := s.busy
	s.mu.RUnlock()
	if busy {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前有写号/签发/出货任务正在执行，禁止中途退出"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	if s.OnShutdown != nil {
		go func() {
			time.Sleep(150 * time.Millisecond)
			s.OnShutdown()
		}()
	}
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	boardList := make([]workflow.BoardSnapshot, 0, len(s.boards))
	for _, b := range s.boards {
		boardList = append(boardList, b)
	}
	sort.Slice(boardList, func(i, j int) bool { return boardList[i].IP < boardList[j].IP })

	var poolSummary pool.Summary
	if s.Pool != nil {
		macCount := s.snapshot.Profile.MACCount
		if !s.snapshot.Connected || macCount <= 0 {
			macCount = 2
		}
		poolSummary = s.Pool.Summary(s.snapshot.SN, s.snapshot.Device.ChipSerial, macCount)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"pki_url":       s.Cfg.PKIURL,
		"agent_port":    s.Cfg.AgentPort,
		"token_set":     s.token != "",
		"operator":      s.operator,
		"target_ip":     s.targetIP,
		"selected_ip":   s.selectedIP,
		"discovered":    s.discovered,
		"boards":        boardList,
		"finish_action": s.Cfg.FinishAction,
		"busy":          s.busy,
		"snapshot":      s.snapshot,
		"pool":          poolSummary,
		"last_message":  s.lastMessage,
		"last_error":    s.lastError,
		"last_result":   s.lastResult,
	})
}

func (s *Server) handleSelect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var body struct {
		IP string `json:"ip"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 无效"})
		return
	}
	ip := strings.TrimSpace(body.IP)
	s.mu.Lock()
	if snap, ok := s.boards[ip]; ok {
		s.selectedIP = ip
		s.snapshot = snap
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "selected_ip": ip})
}

// handleReport 导出单板完整产测与老化报告（format=json|txt，绝不含任何令牌）。
// T5：若指定了 ip 但该设备离线或不在在线列表，直接返回 404，严禁回退导出当前选中的其他板。
func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "json"
	}
	ip := strings.TrimSpace(r.URL.Query().Get("ip"))

	s.mu.RLock()
	var snap workflow.BoardSnapshot
	if ip != "" {
		b, ok := s.boards[ip]
		if !ok || !b.Connected {
			s.mu.RUnlock()
			writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("目标设备 %s 已离线或无在线记录，无法导出报告", ip)})
			return
		}
		snap = b
	} else {
		snap = s.snapshot
	}
	s.mu.RUnlock()

	if !snap.Connected || snap.IP == "" {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "当前无在线主板可导出报告"})
		return
	}
	nameTag := snap.SN
	if nameTag == "" {
		nameTag = strings.ReplaceAll(snap.IP, ".", "-")
	}
	if format == "txt" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"factory-report-%s.txt\"", nameTag))
		_, _ = w.Write([]byte(workflow.FormatReportText(snap)))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"factory-report-%s.json\"", nameTag))
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(snap)
}

func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var body struct {
		FactoryToken *string `json:"factory_token"`
		Operator     *string `json:"operator"`
		TargetIP     *string `json:"target_ip"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 无效"})
		return
	}
	s.mu.Lock()
	if body.FactoryToken != nil {
		s.token = strings.TrimSpace(*body.FactoryToken)
	}
	if body.Operator != nil {
		s.operator = strings.TrimSpace(*body.Operator)
	}
	if body.TargetIP != nil {
		s.targetIP = strings.TrimSpace(*body.TargetIP)
		s.selectedIP = s.targetIP
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token_set": s.hasToken()})
}

func (s *Server) hasToken() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.token != ""
}

func (s *Server) handleParseBarcode(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var body struct {
		Raw string `json:"raw"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 无效"})
		return
	}
	sn, macs, err := board.ParseBarcode(body.Raw)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"sn": sn, "macs": macs})
}

type expectedIdentity struct {
	ExpectedIP        string `json:"expected_ip"`
	ExpectedBootNonce string `json:"expected_boot_nonce"`
	ExpectedStage     string `json:"expected_stage"`
	ExpectedSN        string `json:"expected_sn"`
}

func verifyExpectedBoard(snap workflow.BoardSnapshot, exp expectedIdentity) error {
	if !snap.Connected {
		return fmt.Errorf("目标主板 %s 当前未连接", exp.ExpectedIP)
	}
	if snap.BootNonce != exp.ExpectedBootNonce || snap.Stage != exp.ExpectedStage || snap.SN != exp.ExpectedSN {
		return fmt.Errorf("板卡身份已变化（可能已换板或重启）：当前 nonce=%s stage=%q sn=%q，与确认时不一致，操作已拦截",
			shortNonce(snap.BootNonce), snap.Stage, snap.SN)
	}
	return nil
}

func shortNonce(n string) string {
	if len(n) > 8 {
		return n[:8]
	}
	return n
}

func (s *Server) handleProvision(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var body struct {
		expectedIdentity
		SN       string `json:"sn"`
		MAC1     string `json:"mac1"`
		MAC2     string `json:"mac2"`
		FromPool bool   `json:"from_pool"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 无效"})
		return
	}
	body.ExpectedIP = strings.TrimSpace(body.ExpectedIP)
	body.ExpectedBootNonce = strings.TrimSpace(body.ExpectedBootNonce)
	if body.ExpectedIP == "" || body.ExpectedBootNonce == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少板卡身份绑定参数（expected_ip / expected_boot_nonce）"})
		return
	}
	tok, op, ok := s.beginActionFor(body.ExpectedIP)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有操作正在执行，请稍候"})
		return
	}
	defer s.endAction()

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	snap, err := s.Engine.Inspect(ctx, body.ExpectedIP)
	if err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if err := verifyExpectedBoard(snap, body.expectedIdentity); err != nil {
		s.mu.Lock()
		s.boards[body.ExpectedIP] = snap
		if s.selectedIP == body.ExpectedIP {
			s.snapshot = snap
		}
		s.mu.Unlock()
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "board_identity_changed"})
		return
	}

	poolReserved := false
	if body.FromPool {
		if s.Pool == nil || !s.Pool.Loaded() {
			msg := "当前未导入号池，请先导入 CSV 号池或切换为扫码枪模式"
			s.setOutcome("", msg, nil)
			writeJSON(w, http.StatusConflict, map[string]string{"error": msg, "code": "pool_empty"})
			return
		}
		if err := s.Pool.Reserve(body.SN, body.MAC1, body.MAC2, snap.Device.ChipSerial, body.ExpectedIP, snap.BootNonce); err != nil {
			s.setOutcome("", err.Error(), nil)
			code := http.StatusInternalServerError
			if errors.Is(err, pool.ErrConflict) {
				code = http.StatusConflict
			}
			writeJSON(w, code, map[string]string{"error": err.Error(), "code": "pool_conflict"})
			return
		}
		poolReserved = true
	}

	res, err := s.Engine.ProvisionAndSign(ctx, snap, workflow.ProvisionRequest{
		SN:       body.SN,
		MAC1:     body.MAC1,
		MAC2:     body.MAC2,
		Token:    tok,
		Operator: op,
	})
	if err != nil {
		// 仅当回查确认主板未写入该 SN 时释放保留号码；否则维持 reserved 绑定原板以便续办防重号
		if poolReserved && s.Pool != nil {
			if snapCheck, ierr := s.Engine.Inspect(ctx, body.ExpectedIP); ierr == nil && snapCheck.Connected && strings.TrimSpace(snapCheck.SN) == "" {
				_ = s.Pool.Release(body.SN)
			}
		}
		s.setOutcome("", err.Error(), &res)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error(), "result": res})
		return
	}
	var poolMarkErr error
	if s.Pool != nil {
		poolMarkErr = s.Pool.MarkUsed(res.SN, res.CertSN, snap.Profile.Board, op)
	}
	snapAfter, _ := s.Engine.Inspect(ctx, body.ExpectedIP)
	s.mu.Lock()
	s.snapshot = snapAfter
	s.boards[body.ExpectedIP] = snapAfter
	s.mu.Unlock()
	if res.NeedsReconcile || poolMarkErr != nil {
		warnParts := []string{}
		if res.NeedsReconcile {
			warnParts = append(warnParts, "台账写盘失败（"+res.LedgerError+"）")
		}
		if poolMarkErr != nil {
			warnParts = append(warnParts, "号池状态写盘失败（"+poolMarkErr.Error()+"）")
		}
		warn := "板端写号发证已完成（" + res.SN + "），但" + strings.Join(warnParts, "且") + "，请人工核对"
		s.setOutcome("", warn, &res)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "needs_reconcile": true, "ledger_error": res.LedgerError, "result": res})
		return
	}
	s.setOutcome("写号发证成功（"+res.SN+"），已推进至 pcba-pass，请断电进老化", "", &res)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (s *Server) handleResign(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var body struct {
		expectedIdentity
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 无效"})
		return
	}
	body.ExpectedIP = strings.TrimSpace(body.ExpectedIP)
	body.ExpectedBootNonce = strings.TrimSpace(body.ExpectedBootNonce)
	if body.ExpectedIP == "" || body.ExpectedBootNonce == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少板卡身份绑定参数（expected_ip / expected_boot_nonce）"})
		return
	}
	tok, op, ok := s.beginActionFor(body.ExpectedIP)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有操作正在执行，请稍候"})
		return
	}
	defer s.endAction()

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	snap, err := s.Engine.Inspect(ctx, body.ExpectedIP)
	if err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if err := verifyExpectedBoard(snap, body.expectedIdentity); err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "board_identity_changed"})
		return
	}
	res, err := s.Engine.ResignPCBA(ctx, snap, tok, op)
	if err != nil {
		s.setOutcome("", err.Error(), &res)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	snapAfter, _ := s.Engine.Inspect(ctx, body.ExpectedIP)
	s.mu.Lock()
	s.snapshot = snapAfter
	s.boards[body.ExpectedIP] = snapAfter
	s.mu.Unlock()
	if res.NeedsReconcile {
		warn := "板端补签已完成（" + res.SN + "），但台账写盘失败，请人工核对台账：" + res.LedgerError
		s.setOutcome("", warn, &res)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "needs_reconcile": true, "ledger_error": res.LedgerError, "result": res})
		return
	}
	s.setOutcome("幂等补签成功（"+res.SN+"），证书校验已通过", "", &res)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (s *Server) handleFinish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var body struct {
		expectedIdentity
		QCConfirmed  bool   `json:"qc_confirmed"`
		FinishAction string `json:"finish_action"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 无效"})
		return
	}
	body.ExpectedIP = strings.TrimSpace(body.ExpectedIP)
	body.ExpectedBootNonce = strings.TrimSpace(body.ExpectedBootNonce)
	if body.ExpectedIP == "" || body.ExpectedBootNonce == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "缺少板卡身份绑定参数（expected_ip / expected_boot_nonce）"})
		return
	}
	action := strings.TrimSpace(body.FinishAction)
	if action == "" {
		action = s.Cfg.FinishAction
	}

	_, op, ok := s.beginActionFor(body.ExpectedIP)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有操作正在执行，请稍候"})
		return
	}
	defer s.endAction()

	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	snap, err := s.Engine.Inspect(ctx, body.ExpectedIP)
	if err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	if err := verifyExpectedBoard(snap, body.expectedIdentity); err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "board_identity_changed"})
		return
	}
	fres, err := s.Engine.Finish(ctx, snap, workflow.FinishRequest{
		FinishAction: action,
		QCConfirmed:  body.QCConfirmed,
		Operator:     op,
	})
	if err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	s.mu.Lock()
	s.snapshot.Stage = "shipped"
	s.boards[body.ExpectedIP] = s.snapshot
	s.mu.Unlock()
	if fres.NeedsReconcile {
		warn := "板端已置 shipped，但台账写盘失败，请人工核对台账：" + fres.LedgerError
		s.setOutcome("", warn, nil)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "needs_reconcile": true, "ledger_error": fres.LedgerError})
		return
	}
	s.setOutcome("出货收尾完成（stage → shipped），可打包出货", "", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ledger_file": fres.LedgerFile})
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	s.pollOnce(r.Context())
	s.handleState(w, r)
}

func (s *Server) beginActionFor(ip string) (token, operator string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy || ip == "" {
		return "", "", false
	}
	s.busy = true
	s.lastError = ""
	return s.token, s.operator, true
}

func (s *Server) endAction() {
	s.mu.Lock()
	s.busy = false
	s.mu.Unlock()
}

func (s *Server) setOutcome(msg, errMsg string, res *workflow.ProvisionResult) {
	s.mu.Lock()
	s.lastMessage = msg
	s.lastError = errMsg
	s.lastResult = res
	s.mu.Unlock()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
