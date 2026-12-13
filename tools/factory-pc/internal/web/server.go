package web

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"umi-factory-pc/internal/agentclient"
	"umi-factory-pc/internal/board"
	"umi-factory-pc/internal/config"
	"umi-factory-pc/internal/workflow"
)

//go:embed static/*
var staticFS embed.FS

// Server 提供本地回环 Web 大屏与 HTTP JSON 接口，支持单板操作与多板老化架并发监控（零 SSH）。
type Server struct {
	Cfg    config.Config
	Engine *workflow.Engine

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
	if _, ok := nextBoards[selected]; !ok {
		selected = ips[0]
	}

	s.mu.Lock()
	s.discovered = ips
	s.boards = nextBoards
	s.selectedIP = selected
	s.snapshot = nextBoards[selected]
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
	return mux
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	boardList := make([]workflow.BoardSnapshot, 0, len(s.boards))
	for _, b := range s.boards {
		boardList = append(boardList, b)
	}
	sort.Slice(boardList, func(i, j int) bool { return boardList[i].IP < boardList[j].IP })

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
func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "json"
	}
	ip := strings.TrimSpace(r.URL.Query().Get("ip"))

	s.mu.RLock()
	snap := s.snapshot
	if ip != "" {
		if b, ok := s.boards[ip]; ok {
			snap = b
		}
	}
	s.mu.RUnlock()

	if !snap.Connected && snap.IP == "" {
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

func (s *Server) handleProvision(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var body struct {
		SN   string `json:"sn"`
		MAC1 string `json:"mac1"`
		MAC2 string `json:"mac2"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 无效"})
		return
	}
	ip, tok, op, ok := s.beginAction()
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有操作正在执行或未连接主板"})
		return
	}
	defer s.endAction()

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	snap, err := s.Engine.Inspect(ctx, ip)
	if err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res, err := s.Engine.ProvisionAndSign(ctx, snap, workflow.ProvisionRequest{
		SN:       body.SN,
		MAC1:     body.MAC1,
		MAC2:     body.MAC2,
		Token:    tok,
		Operator: op,
	})
	if err != nil {
		s.setOutcome("", err.Error(), &res)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error(), "result": res})
		return
	}
	snapAfter, _ := s.Engine.Inspect(ctx, ip)
	s.mu.Lock()
	s.snapshot = snapAfter
	s.boards[ip] = snapAfter
	s.mu.Unlock()
	s.setOutcome("写号发证成功（"+res.SN+"），已推进至 pcba-pass，请断电进老化", "", &res)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (s *Server) handleResign(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	ip, tok, op, ok := s.beginAction()
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有操作正在执行或未连接主板"})
		return
	}
	defer s.endAction()

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	snap, err := s.Engine.Inspect(ctx, ip)
	if err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res, err := s.Engine.ResignPCBA(ctx, snap, tok, op)
	if err != nil {
		s.setOutcome("", err.Error(), &res)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	snapAfter, _ := s.Engine.Inspect(ctx, ip)
	s.mu.Lock()
	s.snapshot = snapAfter
	s.boards[ip] = snapAfter
	s.mu.Unlock()
	s.setOutcome("幂等补签成功（"+res.SN+"），证书校验已通过", "", &res)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (s *Server) handleFinish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var body struct {
		QCConfirmed  bool   `json:"qc_confirmed"`
		FinishAction string `json:"finish_action"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	action := strings.TrimSpace(body.FinishAction)
	if action == "" {
		action = s.Cfg.FinishAction
	}

	ip, _, op, ok := s.beginAction()
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有操作正在执行或未连接主板"})
		return
	}
	defer s.endAction()

	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	snap, err := s.Engine.Inspect(ctx, ip)
	if err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	ledgerFile, err := s.Engine.Finish(ctx, snap, workflow.FinishRequest{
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
	s.boards[ip] = s.snapshot
	s.mu.Unlock()
	s.setOutcome("出货收尾完成（stage → shipped），可打包出货", "", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ledger_file": ledgerFile})
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	s.pollOnce(r.Context())
	s.handleState(w, r)
}

func (s *Server) beginAction() (ip, token, operator string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy {
		return "", "", "", false
	}
	ip = s.selectedIP
	if ip == "" {
		ip = s.targetIP
	}
	if ip == "" {
		ip = s.snapshot.IP
	}
	if ip == "" {
		return "", "", "", false
	}
	s.busy = true
	s.lastError = ""
	return ip, s.token, s.operator, true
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
