package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"factory-pc/internal/agentclient"
	"factory-pc/internal/board"
	"factory-pc/internal/buildinfo"
	"factory-pc/internal/config"
	"factory-pc/internal/dhcpserver"
	"factory-pc/internal/ledger"
	"factory-pc/internal/pool"
	"factory-pc/internal/workflow"
)

//go:embed static/*
var staticFS embed.FS

// Server 提供本地回环 Web 大屏与 HTTP JSON 接口，支持单板操作与多板老化架并发监控（零 SSH）。
type Server struct {
	Cfg          config.Config
	Engine       *workflow.Engine
	Pool         *pool.Store            // 可选本地持久化 SN/MAC 号池（支持 CSV 导入、断点续传与防重号）
	DHCP         *dhcpserver.Manager    // 可选内置单网卡 DHCPv4 管理器（直通网卡发 IP 与秒级发现）
	Prefs        UIPrefs                // 本地界面偏好（操作员、提示音、直连网卡自动开启等，绝不含令牌）
	OnShutdown   func()                 // 可选优雅退出回调（网页点击“退出工装”时触发，供无黑窗 GUI 模式使用）
	OnOpenLogDir func(dir string) error // 可选：在桌面资源管理器中打开日志/台账目录

	baseCtx      context.Context
	polling      atomic.Bool // 轮询防重入，避免手动刷新与定时轮询同时叠打老化板
	mu           sync.RWMutex
	uiCloseTimer *time.Timer
	uiCloseGen   uint64        // 定时器代际计数，防止旧回调在 cancel/reschedule 后误触发退出
	uiCloseGrace time.Duration // 页面关闭后等待重连宽限（默认 3s，区分 F5 刷新与真正关窗）
	token        string        // 仅驻留内存，绝不回传明文或落盘
	operator     string
	targetIP     string
	selectedIP   string
	discovered   []string
	boards       map[string]workflow.BoardSnapshot
	snapshot     workflow.BoardSnapshot
	busy         bool
	actionGen    uint64 // 写操作/选板代数递增计数，防止慢 pollOnce 覆盖刚完成的写号/出货状态
	lastMessage  string
	lastError    string
	lastResult   *workflow.ProvisionResult
}

// NewServer 初始化本地 Web 服务。
func NewServer(cfg config.Config, engine *workflow.Engine) *Server {
	return &Server{
		Cfg:      cfg,
		Engine:   engine,
		Prefs:    defaultPrefs(),
		token:    strings.TrimSpace(cfg.FactoryToken),
		operator: strings.TrimSpace(cfg.Operator),
		targetIP: strings.TrimSpace(cfg.TargetIP),
		boards:   make(map[string]workflow.BoardSnapshot),
	}
}

// StartPolling 启动后台轮询，自动发现并并发刷新全部在线主板状态。
func (s *Server) StartPolling(ctx context.Context) {
	s.baseCtx = ctx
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
	if !s.polling.CompareAndSwap(false, true) {
		return
	}
	defer s.polling.Store(false)

	s.mu.RLock()
	busy := s.busy
	curTarget := s.targetIP
	curSel := s.selectedIP
	startGen := s.actionGen
	s.mu.RUnlock()
	if busy {
		return
	}

	pollCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	var (
		ips        []string
		nextBoards map[string]workflow.BoardSnapshot
	)
	if curTarget != "" {
		// 指定 target_ip 直连路径：直接调用 Engine.Inspect
		snap, _ := s.Engine.Inspect(pollCtx, curTarget)
		ips = []string{curTarget}
		nextBoards = map[string]workflow.BoardSnapshot{curTarget: snap}
	} else {
		var priorityIPs []string
		scanCIDRs := s.Cfg.ScanCIDRs
		if s.DHCP != nil {
			if leases := s.DHCP.ActiveIPs(); len(leases) > 0 {
				priorityIPs = leases
			}
			if dhcpCIDR := s.DHCP.SubnetCIDR(); dhcpCIDR != "" {
				if len(scanCIDRs) == 0 {
					scanCIDRs = []string{dhcpCIDR}
				} else {
					has := false
					for _, c := range scanCIDRs {
						if strings.TrimSpace(c) == dhcpCIDR {
							has = true
							break
						}
					}
					if !has {
						scanCIDRs = append(append([]string(nil), scanCIDRs...), dhcpCIDR)
					}
				}
			}
		}

		statuses, err := agentclient.DiscoverStatusesWithPriority(pollCtx, "", priorityIPs, scanCIDRs, s.Cfg.AgentPort, s.Cfg.FactoryKey)
		if err != nil {
			s.mu.Lock()
			if s.busy || s.actionGen != startGen {
				s.mu.Unlock()
				return
			}
			s.discovered = nil
			s.boards = make(map[string]workflow.BoardSnapshot)
			s.snapshot = workflow.BoardSnapshot{Connected: false, Error: err.Error(), UpdatedAtUTC: time.Now().UTC().Format(time.RFC3339)}
			s.mu.Unlock()
			return
		}
		if len(statuses) == 0 {
			s.mu.Lock()
			if s.busy || s.actionGen != startGen {
				s.mu.Unlock()
				return
			}
			s.discovered = nil
			s.selectedIP = ""
			s.boards = make(map[string]workflow.BoardSnapshot)
			s.snapshot = workflow.BoardSnapshot{Connected: false, Error: "等待主板接入", UpdatedAtUTC: time.Now().UTC().Format(time.RFC3339)}
			s.mu.Unlock()
			return
		}

		ips = make([]string, 0, len(statuses))
		for ip := range statuses {
			ips = append(ips, ip)
		}
		sort.Strings(ips)

		// 直接复用探测阶段已拿到的 StatusResponse，避免对满载老化板连续打第二遍 /api/v1/status
		nextBoards = make(map[string]workflow.BoardSnapshot, len(ips))
		var bmu sync.Mutex
		var wg sync.WaitGroup
		for _, ip := range ips {
			ip := ip
			st := statuses[ip]
			wg.Add(1)
			go func() {
				defer wg.Done()
				snap := s.Engine.InspectWithStatus(pollCtx, ip, st)
				bmu.Lock()
				nextBoards[ip] = snap
				bmu.Unlock()
			}()
		}
		wg.Wait()
	}

	// 同板双网口（如 end0 + usbeth 同接工位交换机）返回相同 BootNonce 时自动去重，避免单板被当成两台
	ips, nextBoards = dedupeBoardsByBootNonce(ips, nextBoards, curSel)

	selected := curSel
	var activeSnap workflow.BoardSnapshot
	if selected == "" {
		selected = ips[0]
		activeSnap = nextBoards[selected]
	} else if b, ok := nextBoards[selected]; ok {
		activeSnap = b
	} else if len(ips) == 1 {
		// 单机连续换板场景：旧板已拔出且当前仅 1 台新板在线，自动切换至新板（前端按 boot_nonce 自动清空输入）
		selected = ips[0]
		activeSnap = nextBoards[selected]
	} else {
		// 多板在线且当前选中板离线时不静默切到列表首板，防止误对其他板提交写操作
		activeSnap = workflow.BoardSnapshot{
			IP:           selected,
			Connected:    false,
			Error:        "当前选中主板（" + selected + "）已离线，请在上方列表切换目标板",
			UpdatedAtUTC: time.Now().UTC().Format(time.RFC3339),
		}
	}

	s.mu.Lock()
	if s.busy || s.actionGen != startGen {
		s.mu.Unlock()
		return
	}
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
	mux.HandleFunc("/api/qc/run", s.handleQCRun)
	mux.HandleFunc("/api/finish", s.handleFinish)
	mux.HandleFunc("/api/refresh", s.handleRefresh)
	mux.HandleFunc("/api/shutdown", s.handleShutdown)
	mux.HandleFunc("/api/ui-closed", s.handleUIClosed)
	mux.HandleFunc("/api/pool/import", s.handlePoolImport)
	mux.HandleFunc("/api/pool/skip", s.handlePoolSkip)
	mux.HandleFunc("/api/pool/release", s.handlePoolRelease)
	mux.HandleFunc("/api/pool/clear", s.handlePoolClear)
	mux.HandleFunc("/api/pool/export", s.handlePoolExport)
	mux.HandleFunc("/api/dhcp/nics", s.handleDHCPNICs)
	mux.HandleFunc("/api/dhcp/status", s.handleDHCPStatus)
	mux.HandleFunc("/api/dhcp/connect", s.handleDHCPConnect)
	mux.HandleFunc("/api/dhcp/start", s.handleDHCPStart)
	mux.HandleFunc("/api/dhcp/stop", s.handleDHCPStop)
	mux.HandleFunc("/api/dhcp/setup-nic", s.handleDHCPSetupNIC)
	mux.HandleFunc("/api/dhcp/clear-leases", s.handleDHCPClearLeases)
	mux.HandleFunc("/api/pki-check", s.handlePKICheck)
	mux.HandleFunc("/api/ledger/today", s.handleLedgerToday)
	mux.HandleFunc("/api/open-log-dir", s.handleOpenLogDir)
	mux.HandleFunc("/api/prefs", s.handlePrefs)
	return mux
}

// dedupeBoardsByBootNonce 合并同一块主板双网口（非空 BootNonce 相同）的多余 IP：
// 若其中之一是当前 selectedIP 则优先保留避免界面跳动，否则取排序靠前的 IP。
func dedupeBoardsByBootNonce(ips []string, boards map[string]workflow.BoardSnapshot, curSel string) ([]string, map[string]workflow.BoardSnapshot) {
	if len(ips) <= 1 {
		return ips, boards
	}
	groups := make(map[string][]string)
	for _, ip := range ips {
		snap, ok := boards[ip]
		if !ok || !snap.Connected {
			continue
		}
		nonce := strings.TrimSpace(snap.BootNonce)
		if nonce == "" {
			continue
		}
		groups[nonce] = append(groups[nonce], ip)
	}
	drop := make(map[string]bool)
	for _, list := range groups {
		if len(list) <= 1 {
			continue
		}
		sort.Strings(list)
		keep := list[0]
		for _, ip := range list {
			if ip == curSel {
				keep = ip
				break
			}
		}
		for _, ip := range list {
			if ip != keep {
				drop[ip] = true
			}
		}
	}
	if len(drop) == 0 {
		return ips, boards
	}
	dedupIPs := make([]string, 0, len(ips)-len(drop))
	dedupBoards := make(map[string]workflow.BoardSnapshot, len(boards)-len(drop))
	for _, ip := range ips {
		if drop[ip] {
			continue
		}
		dedupIPs = append(dedupIPs, ip)
		if b, ok := boards[ip]; ok {
			dedupBoards[ip] = b
		}
	}
	return dedupIPs, dedupBoards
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

// handleUIClosed 接收前端 pagehide 通知：等待宽限期（默认 3s）后若无新轮询/页面重连且非 busy，
// 则触发优雅退出，解决 Windows Edge 后台常驻或默认浏览器关窗后进程残留问题（F5 刷新会被 /api/state 取消）。
func (s *Server) handleUIClosed(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	if s.OnShutdown == nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	grace := s.uiCloseGrace
	if grace <= 0 {
		grace = 3 * time.Second
	}
	s.mu.Lock()
	s.scheduleUICloseLocked(grace)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// RequestUIClose 供独立窗口关闭回调调用：空闲时立即触发 OnShutdown，busy 时复用宽限定时器顺延退出，
// 防止写号/签发/收尾中途被窗口关闭强行打断。
func (s *Server) RequestUIClose() {
	s.mu.Lock()
	if s.OnShutdown == nil {
		s.mu.Unlock()
		return
	}
	if s.busy {
		grace := s.uiCloseGrace
		if grace <= 0 {
			grace = 3 * time.Second
		}
		s.scheduleUICloseLocked(grace)
		s.mu.Unlock()
		return
	}
	s.uiCloseGen++
	if s.uiCloseTimer != nil {
		s.uiCloseTimer.Stop()
		s.uiCloseTimer = nil
	}
	onShutdown := s.OnShutdown
	s.mu.Unlock()
	onShutdown()
}

func (s *Server) scheduleUICloseLocked(grace time.Duration) {
	if s.uiCloseTimer != nil {
		s.uiCloseTimer.Stop()
	}
	s.uiCloseGen++
	gen := s.uiCloseGen
	s.uiCloseTimer = time.AfterFunc(grace, func() {
		s.mu.Lock()
		if s.uiCloseTimer == nil || s.uiCloseGen != gen {
			s.mu.Unlock()
			return
		}
		if s.busy {
			if s.baseCtx != nil && s.baseCtx.Err() != nil {
				s.uiCloseTimer = nil
				s.mu.Unlock()
				return
			}
			// 若关窗时正在执行写号/签发/收尾，顺延宽限等待操作结束后再退出，防后台进程孤儿化
			s.scheduleUICloseLocked(grace)
			s.mu.Unlock()
			return
		}
		s.uiCloseTimer = nil
		onShutdown := s.OnShutdown
		s.mu.Unlock()
		if onShutdown != nil {
			onShutdown()
		}
	})
}

func (s *Server) cancelPendingUIClose() {
	s.mu.Lock()
	s.uiCloseGen++
	if s.uiCloseTimer != nil {
		s.uiCloseTimer.Stop()
		s.uiCloseTimer = nil
	}
	s.mu.Unlock()
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("probe") != "1" {
		s.cancelPendingUIClose()
	}
	s.mu.RLock()
	boardList := make([]workflow.BoardSnapshot, 0, len(s.boards))
	for _, b := range s.boards {
		boardList = append(boardList, b)
	}
	tokenSet := s.token != ""
	operator := s.operator
	targetIP := s.targetIP
	selectedIP := s.selectedIP
	discovered := append([]string(nil), s.discovered...)
	busy := s.busy
	snap := s.snapshot
	prefs := s.Prefs
	lastMessage := s.lastMessage
	lastError := s.lastError
	lastResult := s.lastResult
	s.mu.RUnlock()

	sort.Slice(boardList, func(i, j int) bool { return boardList[i].IP < boardList[j].IP })

	var poolSummary pool.Summary
	if s.Pool != nil {
		macCount := snap.Profile.MACCount
		if !snap.Connected || macCount <= 0 {
			macCount = 2
		}
		poolSummary = s.Pool.Summary(snap.SN, snap.Device.ChipSerial, macCount)
	}

	todaySum := s.readTodaySummary()

	writeJSON(w, http.StatusOK, map[string]any{
		"app_version":    buildinfo.Display(),
		"app_commit":     buildinfo.Commit,
		"app_build_time": buildinfo.BuildTime,
		"pki_url":        s.Cfg.PKIURL,
		"agent_port":     s.Cfg.AgentPort,
		"token_set":      tokenSet,
		"operator":       operator,
		"target_ip":      targetIP,
		"selected_ip":    selectedIP,
		"discovered":     discovered,
		"boards":         boardList,
		"finish_action":  s.Cfg.FinishAction,
		"busy":           busy,
		"snapshot":       snap,
		"pool":           poolSummary,
		"dhcp":           s.dhcpStatus(),
		"prefs":          prefs,
		"today":          todaySum,
		"last_message":   lastMessage,
		"last_error":     lastError,
		"last_result":    lastResult,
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
	snap, ok := s.boards[ip]
	if ok && snap.Connected {
		s.actionGen++
		s.selectedIP = ip
		s.snapshot = snap
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "selected_ip": ip})
		return
	}
	curSelected := s.selectedIP
	s.mu.Unlock()
	writeJSON(w, http.StatusNotFound, map[string]any{
		"error":       fmt.Sprintf("目标主板 %s 不在线，无法切换", ip),
		"selected_ip": curSelected,
	})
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
	var savePrefs bool
	var prefsCopy UIPrefs
	s.mu.Lock()
	if body.FactoryToken != nil {
		s.token = strings.TrimSpace(*body.FactoryToken)
	}
	if body.Operator != nil {
		s.operator = strings.TrimSpace(*body.Operator)
		s.Prefs.Operator = s.operator
		prefsCopy = s.Prefs
		savePrefs = true
	}
	if body.TargetIP != nil {
		s.actionGen++
		s.targetIP = strings.TrimSpace(*body.TargetIP)
		s.selectedIP = s.targetIP
	}
	s.mu.Unlock()
	if savePrefs {
		_ = SavePrefs(s.Cfg.LogDir, prefsCopy)
	}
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
	sn = strings.ToUpper(strings.TrimSpace(sn))
	duplicateReason := ""
	if sn != "" {
		s.mu.RLock()
		current := s.snapshot
		s.mu.RUnlock()
		// 当前板已写入同一 SN 属于续办重试（板端复用密钥、平台返回同一证书），不算重号
		if strings.ToUpper(strings.TrimSpace(current.SN)) != sn {
			if err := s.Pool.CheckScanSN(sn, current.Device.ChipSerial); err != nil {
				duplicateReason = err.Error()
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sn":               sn,
		"macs":             macs,
		"duplicate":        duplicateReason != "",
		"duplicate_reason": duplicateReason,
	})
}

func (s *Server) ledgerWriter() *ledger.Writer {
	if s.Engine != nil && s.Engine.Ledger != nil {
		return s.Engine.Ledger
	}
	return &ledger.Writer{Dir: s.Cfg.LogDir}
}

func (s *Server) readTodaySummary() ledger.TodaySummary {
	return s.ledgerWriter().ReadTodaySummary(15)
}

func (s *Server) saveDHCPPrefs(opts dhcpserver.Options, autoStart *bool) {
	s.mu.Lock()
	s.Prefs.DHCP = dhcpserver.Options{
		Interface:  opts.Interface,
		ServerIP:   opts.ServerIP,
		SubnetMask: opts.SubnetMask,
		PoolStart:  opts.PoolStart,
		PoolEnd:    opts.PoolEnd,
		LeaseSec:   opts.LeaseSec,
	}
	if autoStart != nil {
		s.Prefs.DHCPAutoStart = *autoStart
	}
	p := s.Prefs
	s.mu.Unlock()
	_ = SavePrefs(s.Cfg.LogDir, p)
}

func (s *Server) handlePrefs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var body struct {
		InputMode     *string `json:"input_mode"`
		SoundEnabled  *bool   `json:"sound_enabled"`
		DHCPAutoStart *bool   `json:"dhcp_auto_start"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 无效"})
		return
	}
	s.mu.Lock()
	if body.InputMode != nil {
		m := strings.TrimSpace(*body.InputMode)
		if m == "scan" || m == "pool" {
			s.Prefs.InputMode = m
		}
	}
	if body.SoundEnabled != nil {
		v := *body.SoundEnabled
		s.Prefs.SoundEnabled = &v
	}
	if body.DHCPAutoStart != nil {
		s.Prefs.DHCPAutoStart = *body.DHCPAutoStart
	}
	p := s.Prefs
	s.mu.Unlock()
	_ = SavePrefs(s.Cfg.LogDir, p)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "prefs": p})
}

func (s *Server) handlePKICheck(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 GET"})
		return
	}
	rawURL := strings.TrimSpace(s.Cfg.PKIURL)
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "平台地址配置无效"})
		return
	}
	host := u.Host
	hostOnly, _, splitErr := net.SplitHostPort(host)
	if splitErr != nil {
		hostOnly = host
		if u.Scheme == "http" {
			host = net.JoinHostPort(host, "80")
		} else {
			host = net.JoinHostPort(host, "443")
		}
	}
	network := "tcp4"
	if ip := net.ParseIP(hostOnly); ip != nil && ip.To4() == nil {
		network = "tcp"
	}

	dialer := &net.Dialer{Timeout: 5 * time.Second}
	var lastErr error
	for attempt := 1; attempt <= 2; attempt++ {
		if attempt > 1 {
			select {
			case <-r.Context().Done():
				writeJSON(w, http.StatusOK, map[string]any{
					"ok":    false,
					"host":  u.Host,
					"error": "平台检测已取消",
				})
				return
			case <-time.After(300 * time.Millisecond):
			}
		}
		start := time.Now()
		conn, dialErr := dialer.DialContext(r.Context(), network, host)
		if dialErr == nil {
			_ = conn.Close()
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":         true,
				"host":       u.Host,
				"latency_ms": time.Since(start).Milliseconds(),
			})
			return
		}
		lastErr = dialErr
	}
	log.Printf("pki-check: 平台连通检测失败 (%s): %v", host, lastErr)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    false,
		"host":  u.Host,
		"error": fmt.Sprintf("无法连接平台服务器: %v", lastErr),
	})
}

func (s *Server) handleLedgerToday(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 GET"})
		return
	}
	data, fp, err := s.ledgerWriter().ReadTodayFile()
	if err != nil {
		if os.IsNotExist(err) {
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(fp)))
			_, _ = w.Write([]byte(strings.Join(ledger.Header, ",") + "\n"))
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "读取当日台账失败: " + err.Error()})
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(fp)))
	_, _ = w.Write(data)
}

func (s *Server) handleOpenLogDir(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	if s.OnOpenLogDir == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "当前模式不支持打开本地目录"})
		return
	}
	dir := strings.TrimSpace(s.Cfg.LogDir)
	if dir == "" {
		dir = config.DefaultLogDir
	}
	if err := s.OnOpenLogDir(dir); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	abs, _ := filepath.Abs(dir)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "dir": abs})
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
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有操作正在执行，请稍候", "code": "busy"})
		return
	}
	defer s.endAction()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 90*time.Second)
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

	body.SN = strings.ToUpper(strings.TrimSpace(body.SN))

	// 扫码模式没有号池保留这道锁，写号前在服务端核重：同板续办（板端已是该 SN）放行
	if !body.FromPool && strings.ToUpper(strings.TrimSpace(snap.SN)) != body.SN {
		if err := s.Pool.CheckScanSN(body.SN, snap.Device.ChipSerial); err != nil {
			s.setOutcome("", err.Error(), nil)
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "sn_duplicate"})
			return
		}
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
	s.boards[body.ExpectedIP] = snapAfter
	if s.selectedIP == "" || s.selectedIP == body.ExpectedIP {
		s.snapshot = snapAfter
	}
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
		respBody := map[string]any{
			"ok":              true,
			"needs_reconcile": true,
			"warning":         warn,
			"ledger_error":    res.LedgerError,
			"result":          res,
		}
		if poolMarkErr != nil {
			respBody["pool_error"] = poolMarkErr.Error()
		}
		writeJSON(w, http.StatusOK, respBody)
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
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有操作正在执行，请稍候", "code": "busy"})
		return
	}
	defer s.endAction()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 90*time.Second)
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
	s.boards[body.ExpectedIP] = snapAfter
	if s.selectedIP == "" || s.selectedIP == body.ExpectedIP {
		s.snapshot = snapAfter
	}
	s.mu.Unlock()
	if res.NeedsReconcile {
		warn := "板端补签已完成（" + res.SN + "），但台账写盘失败，请人工核对台账：" + res.LedgerError
		s.setOutcome("", warn, &res)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "needs_reconcile": true, "warning": warn, "ledger_error": res.LedgerError, "result": res})
		return
	}
	s.setOutcome("幂等补签成功（"+res.SN+"），证书校验已通过", "", &res)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": res})
}

func (s *Server) handleQCRun(w http.ResponseWriter, r *http.Request) {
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
	_, _, ok := s.beginActionFor(body.ExpectedIP)
	if !ok {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有操作正在执行，请稍候", "code": "busy"})
		return
	}
	defer s.endAction()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Second)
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
	resp, err := s.Engine.RunQC(ctx, snap)
	if err != nil {
		s.setOutcome("", err.Error(), nil)
		var apiErr *agentclient.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict {
			writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": apiErr.Code})
			return
		}
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": err.Error()})
		return
	}
	snap.QC.State = "running"
	snap.QC.Passed = false
	s.mu.Lock()
	s.boards[body.ExpectedIP] = snap
	if s.selectedIP == "" || s.selectedIP == body.ExpectedIP {
		s.snapshot = snap
	}
	s.mu.Unlock()
	s.setOutcome("已触发板端重新执行整机快检，请等待结果刷新", "", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": resp.State, "started": resp.Started, "message": resp.Message})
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
		writeJSON(w, http.StatusConflict, map[string]string{"error": "已有操作正在执行，请稍候", "code": "busy"})
		return
	}
	defer s.endAction()

	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 75*time.Second)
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
	snap.Stage = "shipped"
	s.mu.Lock()
	s.boards[body.ExpectedIP] = snap
	if s.selectedIP == "" || s.selectedIP == body.ExpectedIP {
		s.snapshot = snap
	}
	s.mu.Unlock()
	if fres.NeedsReconcile {
		warn := "板端已置 shipped，但台账写盘失败，请人工核对台账：" + fres.LedgerError
		s.setOutcome("", warn, nil)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "needs_reconcile": true, "warning": warn, "ledger_error": fres.LedgerError})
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
	s.actionGen++
	s.lastError = ""
	return s.token, s.operator, true
}

func (s *Server) endAction() {
	s.mu.Lock()
	s.busy = false
	s.actionGen++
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
