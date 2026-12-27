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
	"factory-pc/internal/proto"
	"factory-pc/internal/workflow"
)

//go:embed static/*
var staticFS embed.FS

const (
	defaultSlowScanInterval = 20 * time.Second
	defaultMissThreshold    = 3
)

// ReconcileItem 描述「板端已发证进 pcba-pass 且 cert_verified=true，但本地号池仍停留在 reserved」的待核对项。
type ReconcileItem struct {
	IP       string `json:"ip"`
	SN       string `json:"sn"`
	Board    string `json:"board"`
	OSFamily string `json:"os_family"`
	MAC1     string `json:"mac1"`
	MAC2     string `json:"mac2,omitempty"`
}

// Server 提供本地回环 Web 大屏与 HTTP JSON 接口，支持单板操作与 30 台多板老化架并发监控（零 SSH）。
type Server struct {
	Cfg          config.Config
	Engine       *workflow.Engine
	Pool         *pool.Store            // 可选本地持久化 SN/MAC 号池
	DHCP         *dhcpserver.Manager    // 可选内置单网卡 DHCPv4 管理器（仅 Windows）
	Prefs        UIPrefs                // 本地界面偏好（绝不含令牌）
	OnShutdown   func()                 // 优雅退出回调
	OnOpenLogDir func(dir string) error // 打开日志/台账目录回调

	baseCtx          context.Context
	polling          atomic.Bool // 快轮询防重入
	slowScanning     atomic.Bool // 20s 慢扫描防重入
	slowScanInterval time.Duration
	missThreshold    int

	mu             sync.RWMutex
	uiCloseTimer   *time.Timer
	uiCloseGen     uint64
	uiCloseGrace   time.Duration
	token          string // 仅驻留内存，绝不回传明文或落盘
	operator       string
	targetIP       string
	selectedIP     string
	discovered     []string
	boards         map[string]workflow.BoardSnapshot
	missCounts     map[string]int
	boardActionGen map[string]uint64
	lastSlowScan   time.Time
	snapshot       workflow.BoardSnapshot
	busy           bool   // 仅锁写操作按钮，绝不阻塞其余老化板监控刷新
	busyIP         string // 当前正在执行写操作的目标主板 IP
	actionGen      uint64
	lastMessage    string
	lastError      string
	lastResult     *workflow.ProvisionResult
}

// NewServer 初始化本地 Web 服务。
func NewServer(cfg config.Config, engine *workflow.Engine) *Server {
	return &Server{
		Cfg:              cfg,
		Engine:           engine,
		Prefs:            defaultPrefs(),
		token:            strings.TrimSpace(cfg.FactoryToken),
		operator:         strings.TrimSpace(cfg.Operator),
		targetIP:         strings.TrimSpace(cfg.TargetIP),
		boards:           make(map[string]workflow.BoardSnapshot),
		missCounts:       make(map[string]int),
		boardActionGen:   make(map[string]uint64),
		slowScanInterval: defaultSlowScanInterval,
		missThreshold:    defaultMissThreshold,
	}
}

func (s *Server) effectiveMissThreshold() int {
	if s.missThreshold > 0 {
		return s.missThreshold
	}
	return defaultMissThreshold
}

func (s *Server) effectiveSlowScanInterval() time.Duration {
	if s.slowScanInterval > 0 {
		return s.slowScanInterval
	}
	return defaultSlowScanInterval
}

// StartPolling 启动后台轮询：2s 快轮询已知在线板与 DHCP 租约 + 20s 异步慢发现合并新板。
func (s *Server) StartPolling(ctx context.Context) {
	s.baseCtx = ctx
	interval := time.Duration(s.Cfg.PollInterval) * time.Second
	if interval <= 0 {
		interval = 2 * time.Second
	}
	go func() {
		s.pollWithOptions(ctx, true)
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
	s.pollWithOptions(ctx, false)
}

func (s *Server) collectScanCIDRs() []string {
	scanCIDRs := append([]string(nil), s.Cfg.ScanCIDRs...)
	if s.DHCP != nil {
		if dhcpCIDR := s.DHCP.SubnetCIDR(); dhcpCIDR != "" {
			has := false
			for _, c := range scanCIDRs {
				if strings.TrimSpace(c) == dhcpCIDR {
					has = true
					break
				}
			}
			if !has {
				scanCIDRs = append(scanCIDRs, dhcpCIDR)
			}
		}
	}
	return scanCIDRs
}

func (s *Server) pollWithOptions(ctx context.Context, forceFullScan bool) {
	if !s.polling.CompareAndSwap(false, true) {
		return
	}
	defer s.polling.Store(false)

	s.mu.RLock()
	curTarget := s.targetIP
	curSel := s.selectedIP
	busy := s.busy
	busyIP := s.busyIP
	startGen := s.actionGen
	lastSlow := s.lastSlowScan
	knownIPs := make([]string, 0, len(s.boards))
	for ip := range s.boards {
		knownIPs = append(knownIPs, ip)
	}
	s.mu.RUnlock()

	pollCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	// 1. 指定 target_ip 直连路径
	if curTarget != "" {
		if busy && busyIP == curTarget {
			return
		}
		snap, err := s.Engine.Inspect(pollCtx, curTarget)
		s.applyDirectTargetResult(curTarget, snap, err == nil, startGen)
		return
	}

	// 2. 自动发现与多板监控路径：
	//    - 2s 快轮询：仅对已知在线板 + DHCP 活跃租约直调 /api/v1/status（无预拨号、Dial=800ms）；
	//    - 20s 慢扫描：后台异步扫 scan_cidrs 合并新板；首轮/手动刷新/无已知板时同步扫一次。
	var fastTargets []string
	seenTarget := make(map[string]struct{}, len(knownIPs)+16)
	addTarget := func(ip string) {
		ip = strings.TrimSpace(ip)
		if ip == "" || (busy && busyIP != "" && ip == busyIP) {
			return
		}
		if _, ok := seenTarget[ip]; !ok {
			seenTarget[ip] = struct{}{}
			fastTargets = append(fastTargets, ip)
		}
	}
	for _, ip := range knownIPs {
		addTarget(ip)
	}
	if s.DHCP != nil {
		for _, ip := range s.DHCP.ActiveIPs() {
			addTarget(ip)
		}
	}
	scanCIDRs := s.collectScanCIDRs()

	now := time.Now()
	needFullNow := forceFullScan || lastSlow.IsZero() || (len(knownIPs) == 0 && len(fastTargets) == 0)

	var statuses map[string]proto.StatusResponse
	if needFullNow {
		if len(fastTargets) == 0 && len(scanCIDRs) == 0 {
			s.setEmptyDiscoveryState("未配置 target_ip 或 scan_cidrs")
			return
		}
		var err error
		statuses, err = agentclient.DiscoverStatusesWithPriority(pollCtx, "", fastTargets, scanCIDRs, s.Cfg.AgentPort, s.Cfg.FactoryKey)
		if err != nil {
			s.setEmptyDiscoveryState(err.Error())
			return
		}
		s.mu.Lock()
		s.lastSlowScan = now
		s.mu.Unlock()
	} else {
		if len(fastTargets) > 0 {
			statuses = agentclient.ProbeStatusesDirect(pollCtx, fastTargets, s.Cfg.AgentPort, s.Cfg.FactoryKey)
		}
		// 到达 20s 周期时后台异步触发慢扫描合并新上线主板，不阻塞当前 2s 快轮询
		if len(scanCIDRs) > 0 && now.Sub(lastSlow) >= s.effectiveSlowScanInterval() {
			s.triggerAsyncSlowScan(ctx, scanCIDRs)
		}
	}

	// 并发调用 InspectWithStatus（仅执行必要校时，复用已拿到的 StatusResponse；跳过正在执行写操作的 busyIP）
	inspected := make(map[string]workflow.BoardSnapshot, len(statuses))
	if len(statuses) > 0 {
		var bmu sync.Mutex
		var wg sync.WaitGroup
		for ip, st := range statuses {
			if busy && busyIP != "" && ip == busyIP {
				continue
			}
			ip := ip
			st := st
			wg.Add(1)
			go func() {
				defer wg.Done()
				snap := s.Engine.InspectWithStatus(pollCtx, ip, st)
				bmu.Lock()
				inspected[ip] = snap
				bmu.Unlock()
			}()
		}
		wg.Wait()
	}

	s.mergePolledBoards(inspected, curSel, startGen)
}

func (s *Server) triggerAsyncSlowScan(parentCtx context.Context, scanCIDRs []string) {
	if !s.slowScanning.CompareAndSwap(false, true) {
		return
	}
	s.mu.Lock()
	s.lastSlowScan = time.Now()
	s.mu.Unlock()

	if parentCtx == nil {
		parentCtx = context.Background()
	}
	go func() {
		defer s.slowScanning.Store(false)
		scanCtx, cancel := context.WithTimeout(parentCtx, 15*time.Second)
		defer cancel()
		statuses, err := agentclient.DiscoverStatusesWithPriority(scanCtx, "", nil, scanCIDRs, s.Cfg.AgentPort, s.Cfg.FactoryKey)
		if err != nil || len(statuses) == 0 {
			return
		}
		// 仅将尚不在 s.boards 中的新板合并进在线列表
		s.mu.RLock()
		existing := make(map[string]bool, len(s.boards))
		for ip := range s.boards {
			existing[ip] = true
		}
		curSel := s.selectedIP
		s.mu.RUnlock()

		newSnaps := make(map[string]workflow.BoardSnapshot)
		for ip, st := range statuses {
			if existing[ip] {
				continue
			}
			newSnaps[ip] = s.Engine.InspectWithStatus(scanCtx, ip, st)
		}
		if len(newSnaps) == 0 {
			return
		}
		s.mergeDiscoveredNewBoards(newSnaps, curSel)
	}()
}

func (s *Server) applyDirectTargetResult(ip string, snap workflow.BoardSnapshot, ok bool, startGen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.actionGen != startGen || (s.busy && s.busyIP == ip) {
		return
	}
	if s.missCounts == nil {
		s.missCounts = make(map[string]int)
	}
	if ok {
		s.missCounts[ip] = 0
		s.discovered = []string{ip}
		s.boards = map[string]workflow.BoardSnapshot{ip: snap}
		s.selectedIP = ip
		s.snapshot = snap
		return
	}
	s.missCounts[ip]++
	if prev, hasPrev := s.boards[ip]; hasPrev && prev.Connected && s.missCounts[ip] < s.effectiveMissThreshold() {
		// 3 次连续失联防抖内维持原在线快照，避免瞬时高负载抖动清空表单
		return
	}
	s.discovered = []string{ip}
	s.boards = map[string]workflow.BoardSnapshot{ip: snap}
	s.selectedIP = ip
	s.snapshot = snap
}

func (s *Server) setEmptyDiscoveryState(errMsg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy {
		return
	}
	s.discovered = nil
	s.boards = make(map[string]workflow.BoardSnapshot)
	s.missCounts = make(map[string]int)
	s.selectedIP = ""
	s.snapshot = workflow.BoardSnapshot{
		Connected:    false,
		Error:        errMsg,
		UpdatedAtUTC: time.Now().UTC().Format(time.RFC3339),
	}
}

func (s *Server) mergeDiscoveredNewBoards(newSnaps map[string]workflow.BoardSnapshot, curSel string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.targetIP != "" {
		// 用户已切至手动指定 target_ip，丢弃在途异步慢扫描结果避免污染 s.boards
		return
	}
	if s.missCounts == nil {
		s.missCounts = make(map[string]int)
	}
	merged := make(map[string]workflow.BoardSnapshot, len(s.boards)+len(newSnaps))
	for ip, b := range s.boards {
		merged[ip] = b
	}
	for ip, b := range newSnaps {
		if _, exists := merged[ip]; !exists {
			merged[ip] = b
			s.missCounts[ip] = 0
		}
	}
	ips := sortedBoardIPs(merged)
	ips, merged = dedupeBoardsByBootNonce(ips, merged, curSel)
	s.discovered = ips
	s.boards = merged
	if s.selectedIP == "" && len(ips) > 0 {
		s.selectedIP = ips[0]
		s.snapshot = merged[s.selectedIP]
	}
}

// mergePolledBoards 将本轮快轮询结果按 3 次连续失联防抖合并进 s.boards；
// s.busy 期间绝不阻断其余老化板刷新，仅按 busyIP 与每板 boardActionGen 保护刚执行写操作的主板不被陈旧轮询覆盖。
func (s *Server) mergePolledBoards(inspected map[string]workflow.BoardSnapshot, curSel string, startGen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.missCounts == nil {
		s.missCounts = make(map[string]int)
	}
	threshold := s.effectiveMissThreshold()
	nextBoards := make(map[string]workflow.BoardSnapshot, len(s.boards)+len(inspected))

	// 1. 本轮有响应的板卡（跳过正在写操作或在本轮轮询开始后刚完成写操作的板卡）
	for ip, snap := range inspected {
		if (s.busy && ip == s.busyIP) || s.boardActionGen[ip] > startGen {
			if prev, ok := s.boards[ip]; ok {
				nextBoards[ip] = prev
			}
			continue
		}
		nextBoards[ip] = snap
		s.missCounts[ip] = 0
	}

	// 2. 本轮未响应的既有在线板：连续 3 轮失败前保留在线快照，防高负载抖动误判离线
	for ip, prev := range s.boards {
		if _, got := nextBoards[ip]; got {
			continue
		}
		if (s.busy && ip == s.busyIP) || s.boardActionGen[ip] > startGen {
			nextBoards[ip] = prev
			continue
		}
		s.missCounts[ip]++
		if s.missCounts[ip] < threshold {
			nextBoards[ip] = prev
		} else {
			delete(s.missCounts, ip)
		}
	}

	if len(nextBoards) == 0 {
		s.discovered = nil
		s.boards = make(map[string]workflow.BoardSnapshot)
		s.selectedIP = ""
		s.snapshot = workflow.BoardSnapshot{
			Connected:    false,
			Error:        "等待主板接入",
			UpdatedAtUTC: time.Now().UTC().Format(time.RFC3339),
		}
		return
	}

	ips := sortedBoardIPs(nextBoards)
	ips, nextBoards = dedupeBoardsByBootNonce(ips, nextBoards, curSel)

	selected := s.selectedIP
	if selected == "" {
		selected = curSel
	}
	var activeSnap workflow.BoardSnapshot
	if selected == "" {
		selected = ips[0]
		activeSnap = nextBoards[selected]
	} else if b, ok := nextBoards[selected]; ok {
		activeSnap = b
	} else if len(ips) == 1 {
		selected = ips[0]
		activeSnap = nextBoards[selected]
	} else {
		activeSnap = workflow.BoardSnapshot{
			IP:           selected,
			Connected:    false,
			Error:        "当前选中主板（" + selected + "）已离线，请在上方列表切换目标板",
			UpdatedAtUTC: time.Now().UTC().Format(time.RFC3339),
		}
	}

	s.discovered = ips
	s.boards = nextBoards
	s.selectedIP = selected
	s.snapshot = activeSnap
}

func sortedBoardIPs(m map[string]workflow.BoardSnapshot) []string {
	ips := make([]string, 0, len(m))
	for ip := range m {
		ips = append(ips, ip)
	}
	sort.Strings(ips)
	return ips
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
	mux.HandleFunc("/api/aging/reset", s.handleAgingReset)
	mux.HandleFunc("/api/finish", s.handleFinish)
	mux.HandleFunc("/api/refresh", s.handleRefresh)
	mux.HandleFunc("/api/shutdown", s.handleShutdown)
	mux.HandleFunc("/api/ui-closed", s.handleUIClosed)
	mux.HandleFunc("/api/pool/import", s.handlePoolImport)
	mux.HandleFunc("/api/pool/skip", s.handlePoolSkip)
	mux.HandleFunc("/api/pool/release", s.handlePoolRelease)
	mux.HandleFunc("/api/pool/clear", s.handlePoolClear)
	mux.HandleFunc("/api/pool/export", s.handlePoolExport)
	mux.HandleFunc("/api/pool/reconcile", s.handlePoolReconcile)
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

func (s *Server) effectiveSNPrefix(snap workflow.BoardSnapshot) string {
	if pfx := strings.ToUpper(strings.TrimSpace(snap.Capabilities.SNPrefix)); pfx != "" {
		return pfx
	}
	if pfx := strings.ToUpper(strings.TrimSpace(snap.Profile.SNPrefix)); pfx != "" {
		return pfx
	}
	if len(s.Cfg.BoardSNPrefixes) > 0 && strings.TrimSpace(snap.Profile.Board) != "" {
		if pfx, ok := s.Cfg.BoardSNPrefixes[snap.Profile.Board]; ok {
			return strings.ToUpper(strings.TrimSpace(pfx))
		}
	}
	return ""
}

func (s *Server) detectPendingReconcile(boardList []workflow.BoardSnapshot) []ReconcileItem {
	if s.Pool == nil || !s.Pool.Loaded() {
		return nil
	}
	var out []ReconcileItem
	seenSN := make(map[string]bool)
	for _, b := range boardList {
		if !b.Connected || b.Stage != "pcba-pass" || !b.CertVerified {
			continue
		}
		sn := strings.ToUpper(strings.TrimSpace(b.SN))
		if sn == "" || seenSN[sn] {
			continue
		}
		if entry, ok := s.Pool.FindReservedBySN(sn); ok {
			seenSN[sn] = true
			m1, m2 := workflow.SnapshotMACs(b)
			if m1 == "" {
				m1 = entry.MAC1
			}
			if m2 == "" {
				m2 = entry.MAC2
			}
			out = append(out, ReconcileItem{
				IP:       b.IP,
				SN:       sn,
				Board:    b.Profile.Board,
				OSFamily: b.Profile.OSFamily,
				MAC1:     m1,
				MAC2:     m2,
			})
		}
	}
	return out
}

// dedupeBoardsByBootNonce 合并同一块主板双网口（非空 BootNonce 相同）的多余 IP。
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
		macCount := 0
		if snap.Connected {
			macCount = snap.Profile.MACCount
		}
		poolSummary = s.Pool.SummaryFor(pool.MatchQuery{
			BoardSN:    snap.SN,
			ChipSerial: snap.Device.ChipSerial,
			BoardName:  snap.Profile.Board,
			SNPrefix:   s.effectiveSNPrefix(snap),
			MACCount:   macCount,
			IP:         snap.IP,
			BootNonce:  snap.BootNonce,
		})
	}

	pendingReconcile := s.detectPendingReconcile(boardList)
	if pendingReconcile == nil {
		pendingReconcile = []ReconcileItem{}
	}
	todaySum := s.readTodaySummary()

	writeJSON(w, http.StatusOK, map[string]any{
		"app_version":       buildinfo.Display(),
		"app_commit":        buildinfo.Commit,
		"app_build_time":    buildinfo.BuildTime,
		"pki_url":           s.Cfg.PKIURL,
		"agent_port":        s.Cfg.AgentPort,
		"token_set":         tokenSet,
		"operator":          operator,
		"target_ip":         targetIP,
		"selected_ip":       selectedIP,
		"discovered":        discovered,
		"boards":            boardList,
		"finish_action":     s.Cfg.FinishAction,
		"busy":              busy,
		"snapshot":          snap,
		"pool":              poolSummary,
		"pending_reconcile": pendingReconcile,
		"dhcp":              s.dhcpStatus(),
		"prefs":             prefs,
		"today":             todaySum,
		"last_message":      lastMessage,
		"last_error":        lastError,
		"last_result":       lastResult,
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
	m1, m2 := "", ""
	if len(macs) >= 1 {
		m1 = macs[0]
	}
	if len(macs) >= 2 {
		m2 = macs[1]
	}
	duplicateReason := ""
	s.mu.RLock()
	current := s.snapshot
	s.mu.RUnlock()
	if sn != "" || m1 != "" {
		curBoardSN := strings.TrimSpace(current.SN)
		// 当前板已写入同一 SN 属于续办重试，不算重号；
		// 若仅扫 MAC（第 2 步分步扫码），传入当前板已写入的 curBoardSN 作为 MAC 归属豁免，防断网续办/返修被历史 MAC 误拦截
		if sn == "" || !strings.EqualFold(curBoardSN, sn) {
			if err := s.Pool.CheckScanIdentityWithExempt(sn, m1, m2, curBoardSN, current.Device.ChipSerial, current.IP, current.BootNonce); err != nil {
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
	body.MAC1 = strings.ToLower(strings.TrimSpace(body.MAC1))
	body.MAC2 = strings.ToLower(strings.TrimSpace(body.MAC2))

	// 叠加板端 capabilities.sn_prefix 与 PC 配置 board_sn_prefixes 双重防混板强校（409 拦截）
	effectivePrefix := s.effectiveSNPrefix(snap)
	if effectivePrefix != "" {
		snap.Profile.SNPrefix = effectivePrefix
		snap.Capabilities.SNPrefix = effectivePrefix
		if !strings.HasPrefix(body.SN, effectivePrefix) {
			msg := fmt.Sprintf("SN %s 不符合板型 %s 要求的前缀 %s（疑似混板，已拦截）", body.SN, snap.Profile.Board, effectivePrefix)
			s.setOutcome("", msg, nil)
			writeJSON(w, http.StatusConflict, map[string]string{"error": msg, "code": "sn_prefix_mismatch"})
			return
		}
	}

	// 校验精确 mac_count（例如单网口板禁止传 MAC2）
	if err := board.ValidateIdentity(snap.Profile, body.SN, body.MAC1, body.MAC2); err != nil {
		s.setOutcome("", err.Error(), nil)
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "identity_mismatch"})
		return
	}

	sameBoardRework := snap.Stage == "pcba" && strings.EqualFold(strings.TrimSpace(snap.SN), body.SN)

	// 扫码模式防重号与防重 MAC（同板续办放行）
	if !body.FromPool && !sameBoardRework {
		if err := s.Pool.CheckScanIdentity(body.SN, body.MAC1, body.MAC2, snap.Device.ChipSerial, body.ExpectedIP, snap.BootNonce); err != nil {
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
		if err := s.Pool.ReserveWithCheck(pool.ReserveRequest{
			SN:             body.SN,
			MAC1:           body.MAC1,
			MAC2:           body.MAC2,
			MACCount:       snap.Profile.MACCount,
			BoardName:      snap.Profile.Board,
			SNPrefix:       effectivePrefix,
			ChipSerial:     snap.Device.ChipSerial,
			IP:             body.ExpectedIP,
			BootNonce:      snap.BootNonce,
			AllowReuseUsed: sameBoardRework,
		}); err != nil {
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
		if poolReserved && !sameBoardRework && s.Pool != nil {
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
	if snapAfter, ierr := s.Engine.Inspect(ctx, body.ExpectedIP); ierr == nil && snapAfter.Connected {
		s.mu.Lock()
		s.boards[body.ExpectedIP] = snapAfter
		if s.selectedIP == "" || s.selectedIP == body.ExpectedIP {
			s.snapshot = snapAfter
		}
		s.mu.Unlock()
	}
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
	// 补签成功后同步核销号池（消除 reserved 悬挂）
	var poolMarkErr error
	if s.Pool != nil {
		poolMarkErr = s.Pool.MarkUsed(res.SN, res.CertSN, snap.Profile.Board, op)
	}
	if snapAfter, ierr := s.Engine.Inspect(ctx, body.ExpectedIP); ierr == nil && snapAfter.Connected {
		s.mu.Lock()
		s.boards[body.ExpectedIP] = snapAfter
		if s.selectedIP == "" || s.selectedIP == body.ExpectedIP {
			s.snapshot = snapAfter
		}
		s.mu.Unlock()
	}
	if res.NeedsReconcile || poolMarkErr != nil {
		warnParts := []string{}
		if res.NeedsReconcile {
			warnParts = append(warnParts, "台账写盘失败（"+res.LedgerError+"）")
		}
		if poolMarkErr != nil {
			warnParts = append(warnParts, "号池状态写盘失败（"+poolMarkErr.Error()+"）")
		}
		warn := "板端补签已完成（" + res.SN + "），但" + strings.Join(warnParts, "且") + "，请人工核对"
		s.setOutcome("", warn, &res)
		respBody := map[string]any{"ok": true, "needs_reconcile": true, "warning": warn, "ledger_error": res.LedgerError, "result": res}
		if poolMarkErr != nil {
			respBody["pool_error"] = poolMarkErr.Error()
		}
		writeJSON(w, http.StatusOK, respBody)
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

func (s *Server) handleAgingReset(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	var body struct {
		expectedIdentity
		Reboot *bool  `json:"reboot"`
		Reason string `json:"reason"`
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
	if body.ExpectedStage != "pcba-pass" {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "解锁重跑老化仅允许在 pcba-pass 老化失败态执行", "code": "stage_mismatch"})
		return
	}
	reboot := true
	if body.Reboot != nil {
		reboot = *body.Reboot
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

	res, err := s.Engine.ResetAging(ctx, snap, workflow.AgingResetRequest{
		Reboot:   reboot,
		Reason:   body.Reason,
		Operator: op,
	})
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

	snap.AgingFail = ""
	snap.Aging = proto.AgingStatus{Status: "idle"}
	if !reboot {
		if snapAfter, ierr := s.Engine.Inspect(ctx, body.ExpectedIP); ierr == nil && snapAfter.Connected {
			snap = snapAfter
		}
	}
	s.mu.Lock()
	s.boards[body.ExpectedIP] = snap
	if s.selectedIP == "" || s.selectedIP == body.ExpectedIP {
		s.snapshot = snap
	}
	s.mu.Unlock()

	if res.NeedsReconcile {
		warn := "板端已解锁老化失败，但台账写盘失败，请人工核对台账：" + res.LedgerError
		s.setOutcome("", warn, nil)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              true,
			"stage":           res.Stage,
			"action":          res.Action,
			"cleared_reason":  res.ClearedReason,
			"needs_reconcile": true,
			"warning":         warn,
			"ledger_error":    res.LedgerError,
		})
		return
	}

	msg := "已解锁老化失败，主板正在重启重跑老化"
	if res.Action != "reboot" {
		msg = "已解锁老化失败记录（当前未触发重启）"
	}
	s.setOutcome(msg, "", nil)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"stage":          res.Stage,
		"action":         res.Action,
		"cleared_reason": res.ClearedReason,
		"ledger_file":    res.LedgerFile,
	})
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
		if fres.NeedsReconcile {
			warn := fres.ReconcileMessage
			if warn == "" {
				warn = err.Error()
			}
			s.setOutcome("", warn, nil)
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":              false,
				"needs_reconcile": true,
				"warning":         warn,
				"ledger_file":     fres.LedgerFile,
				"ledger_error":    fres.LedgerError,
			})
			return
		}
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
	msg := "出货收尾完成（stage → shipped），可打包出货"
	if fres.ReconcileMessage != "" {
		msg = "出货收尾完成（" + fres.ReconcileMessage + "），可打包出货"
	}
	s.setOutcome(msg, "", nil)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ledger_file": fres.LedgerFile})
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	s.pollWithOptions(r.Context(), true)
	s.handleState(w, r)
}

func (s *Server) beginActionFor(ip string) (token, operator string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy || ip == "" {
		return "", "", false
	}
	s.busy = true
	s.busyIP = ip
	s.actionGen++
	if s.boardActionGen == nil {
		s.boardActionGen = make(map[string]uint64)
	}
	s.boardActionGen[ip] = s.actionGen
	s.lastError = ""
	return s.token, s.operator, true
}

func (s *Server) beginGlobalAction() (operator string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.busy {
		return "", false
	}
	s.busy = true
	s.busyIP = ""
	s.actionGen++
	s.lastError = ""
	return s.operator, true
}

func (s *Server) endAction() {
	s.mu.Lock()
	ip := s.busyIP
	s.busy = false
	s.busyIP = ""
	s.actionGen++
	if ip != "" {
		if s.boardActionGen == nil {
			s.boardActionGen = make(map[string]uint64)
		}
		s.boardActionGen[ip] = s.actionGen
	}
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
