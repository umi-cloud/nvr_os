package web

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"strings"
	"sync"
	"time"

	"umi-factory-pc/internal/board"
	"umi-factory-pc/internal/config"
	"umi-factory-pc/internal/sshclient"
	"umi-factory-pc/internal/workflow"
)

//go:embed static/*
var staticFS embed.FS

// Server 提供本地回环 Web 大屏与 HTTP JSON 接口，负责后台发现主板与执行工位操作。
type Server struct {
	Cfg    config.Config
	Dialer sshclient.Dialer
	Engine *workflow.Engine

	mu          sync.RWMutex
	token       string // 仅驻留内存，绝不回传明文或落盘
	operator    string
	targetIP    string
	discovered  []string
	snapshot    workflow.BoardSnapshot
	busy        bool
	lastMessage string
	lastError   string
	lastResult  *workflow.ProvisionResult
}

// NewServer 初始化本地 Web 服务。
func NewServer(cfg config.Config, dialer sshclient.Dialer, engine *workflow.Engine) *Server {
	return &Server{
		Cfg:      cfg,
		Dialer:   dialer,
		Engine:   engine,
		token:    strings.TrimSpace(cfg.FactoryToken),
		operator: strings.TrimSpace(cfg.Operator),
		targetIP: strings.TrimSpace(cfg.TargetIP),
	}
}

// StartPolling 启动后台轮询，自动发现并刷新主板测试状态。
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
	curIP := s.targetIP
	s.mu.RUnlock()
	if busy {
		return
	}

	pollCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	if curIP == "" {
		ips, err := sshclient.Discover(pollCtx, s.Cfg.TargetIP, s.Cfg.ScanCIDRs, s.Cfg.SSHPort)
		s.mu.Lock()
		s.discovered = ips
		if err != nil {
			s.snapshot = workflow.BoardSnapshot{Connected: false, Error: err.Error(), UpdatedAtUTC: time.Now().UTC().Format(time.RFC3339)}
			s.mu.Unlock()
			return
		}
		if len(ips) == 0 {
			s.snapshot = workflow.BoardSnapshot{Connected: false, Error: "等待主板接入（未发现开放 SSH 的设备）", UpdatedAtUTC: time.Now().UTC().Format(time.RFC3339)}
			s.mu.Unlock()
			return
		}
		curIP = ips[0]
		s.mu.Unlock()
	}

	runner, err := s.Dialer.Dial(pollCtx, curIP)
	if err != nil {
		s.mu.Lock()
		s.snapshot = workflow.BoardSnapshot{
			IP:           curIP,
			Connected:    false,
			Error:        "等待主板上线：" + err.Error(),
			UpdatedAtUTC: time.Now().UTC().Format(time.RFC3339),
		}
		s.mu.Unlock()
		return
	}
	defer runner.Close()

	snap, _ := s.Engine.Inspect(pollCtx, runner, curIP)
	s.mu.Lock()
	s.snapshot = snap
	s.mu.Unlock()
}

// Handler 返回 HTTP 路由处理器。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	sub, _ := fs.Sub(staticFS, "static")
	mux.Handle("/", http.FileServer(http.FS(sub)))
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/session", s.handleSession)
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
	writeJSON(w, http.StatusOK, map[string]any{
		"pki_url":       s.Cfg.PKIURL,
		"token_set":     s.token != "",
		"operator":      s.operator,
		"target_ip":     s.targetIP,
		"discovered":    s.discovered,
		"finish_action": s.Cfg.FinishAction,
		"busy":          s.busy,
		"snapshot":      s.snapshot,
		"last_message":  s.lastMessage,
		"last_error":    s.lastError,
		"last_result":   s.lastResult,
	})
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
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有操作正在执行，请稍候"})
		return
	}
	defer s.endAction()

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	runner, err := s.Dialer.Dial(ctx, ip)
	if err != nil {
		s.setOutcome("", "SSH 连接主板失败："+err.Error(), nil)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "SSH 连接主板失败：" + err.Error()})
		return
	}
	defer runner.Close()

	snap, err := s.Engine.Inspect(ctx, runner, ip)
	if err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res, err := s.Engine.ProvisionAndSign(ctx, runner, snap, workflow.ProvisionRequest{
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
	snapAfter, _ := s.Engine.Inspect(ctx, runner, ip)
	s.mu.Lock()
	s.snapshot = snapAfter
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
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有操作正在执行，请稍候"})
		return
	}
	defer s.endAction()

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	runner, err := s.Dialer.Dial(ctx, ip)
	if err != nil {
		s.setOutcome("", "SSH 连接主板失败："+err.Error(), nil)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "SSH 连接主板失败：" + err.Error()})
		return
	}
	defer runner.Close()

	snap, err := s.Engine.Inspect(ctx, runner, ip)
	if err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	res, err := s.Engine.ResignPCBA(ctx, runner, snap, tok, op)
	if err != nil {
		s.setOutcome("", err.Error(), &res)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	snapAfter, _ := s.Engine.Inspect(ctx, runner, ip)
	s.mu.Lock()
	s.snapshot = snapAfter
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
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有操作正在执行，请稍候"})
		return
	}
	defer s.endAction()

	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()

	runner, err := s.Dialer.Dial(ctx, ip)
	if err != nil {
		s.setOutcome("", "SSH 连接主板失败："+err.Error(), nil)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "SSH 连接主板失败：" + err.Error()})
		return
	}
	defer runner.Close()

	snap, err := s.Engine.Inspect(ctx, runner, ip)
	if err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	ledgerFile, err := s.Engine.Finish(ctx, runner, snap, workflow.FinishRequest{
		FinishAction: action,
		QCConfirmed:  body.QCConfirmed,
		Operator:     op,
	})
	if err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	if action == "none" {
		snapAfter, _ := s.Engine.Inspect(ctx, runner, ip)
		s.mu.Lock()
		s.snapshot = snapAfter
		s.mu.Unlock()
	}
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
	ip = s.targetIP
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
