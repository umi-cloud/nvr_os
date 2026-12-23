package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"factory-pc/internal/dhcpserver"
)

func (s *Server) handleDHCPNICs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 GET"})
		return
	}
	if s.DHCP == nil {
		writeJSON(w, http.StatusOK, map[string]any{"nics": []dhcpserver.NICInfo{}, "is_admin": dhcpserver.IsAdmin()})
		return
	}
	nics, err := s.DHCP.ListNICs()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if nics == nil {
		nics = []dhcpserver.NICInfo{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"nics":     nics,
		"is_admin": s.DHCP.Status().IsAdmin,
	})
}

func (s *Server) handleDHCPStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 GET"})
		return
	}
	if s.DHCP == nil {
		writeJSON(w, http.StatusOK, dhcpserver.Status{Leases: []dhcpserver.LeaseInfo{}})
		return
	}
	writeJSON(w, http.StatusOK, s.DHCP.Status())
}

func (s *Server) handleDHCPStart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	if s.DHCP == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "内置 DHCP 模块未初始化"})
		return
	}
	var req dhcpserver.Options
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 无效"})
		return
	}
	parentCtx := s.baseCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if err := s.DHCP.Start(parentCtx, req); err != nil {
		var gwErr *dhcpserver.GatewayBlockedError
		if errors.As(err, &gwErr) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":     gwErr.Error(),
				"code":      "gateway_blocked",
				"interface": gwErr.Interface,
				"gateways":  gwErr.Gateways,
			})
			return
		}
		if errors.Is(err, dhcpserver.ErrPortConflict) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": err.Error(),
				"code":  "port_conflict",
			})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	s.saveDHCPPrefs(req, nil)
	go s.pollOnce(parentCtx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"status": s.DHCP.Status(),
	})
}

// handleDHCPConnect 将「配置网卡 IP/防火墙 + 启动 DHCP」合并为一步到位：
// 若所选网卡尚无目标静态 IP，则自动执行提权配置并等待生效，随后立即拉起 DHCP 并持久化偏好。
func (s *Server) handleDHCPConnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	if s.DHCP == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "内置 DHCP 模块未初始化"})
		return
	}
	var body struct {
		dhcpserver.Options
		AutoStart *bool `json:"auto_start"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 无效"})
		return
	}
	req := body.Options
	if strings.TrimSpace(req.ServerIP) == "" {
		req.ServerIP = dhcpserver.DefaultServerIP
	}
	if strings.TrimSpace(req.SubnetMask) == "" {
		req.SubnetMask = dhcpserver.DefaultSubnetMask
	}
	if strings.TrimSpace(req.PoolStart) == "" {
		req.PoolStart = dhcpserver.DefaultPoolStart
	}
	if strings.TrimSpace(req.PoolEnd) == "" {
		req.PoolEnd = dhcpserver.DefaultPoolEnd
	}
	if req.LeaseSec <= 0 {
		req.LeaseSec = dhcpserver.DefaultLeaseSec
	}
	if _, err := dhcpserver.ValidateOptions(req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}

	nics, err := s.DHCP.ListNICs()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "枚举网卡失败: " + err.Error()})
		return
	}
	var target *dhcpserver.NICInfo
	for i := range nics {
		if nics[i].Name == req.Interface {
			target = &nics[i]
			break
		}
	}
	if target == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("未找到网卡 %q，请点击刷新重试", req.Interface)})
		return
	}
	// 先做网关防呆，严禁在未确认时修改带默认网关的外网口
	if target.HasGateway && !req.ForceAllowGateway {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":     fmt.Sprintf("网卡 %q 存在默认网关（%s），疑似外网/办公网卡，已拦截", target.Name, strings.Join(target.Gateways, ", ")),
			"code":      "gateway_blocked",
			"interface": target.Name,
			"gateways":  target.Gateways,
		})
		return
	}

	var steps []string
	if !target.HasIPv4(req.ServerIP) || !s.DHCP.FirewallReady() {
		res := s.DHCP.SetupNIC(target.Name, req.ServerIP, req.SubnetMask)
		if !res.OK {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": res.Error, "steps": res.Steps})
			return
		}
		steps = append(steps, res.Steps...)
		// 等待 Windows 网卡静态 IP 生效（最多 3.5 秒）
		deadline := time.Now().Add(3500 * time.Millisecond)
		for time.Now().Before(deadline) {
			curNICs, err := s.DHCP.ListNICs()
			if err == nil {
				found := false
				for _, n := range curNICs {
					if n.Name == target.Name && n.HasIPv4(req.ServerIP) {
						found = true
						break
					}
				}
				if found {
					break
				}
			}
			time.Sleep(250 * time.Millisecond)
		}
	}

	parentCtx := s.baseCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	if err := s.DHCP.Start(parentCtx, req); err != nil {
		var gwErr *dhcpserver.GatewayBlockedError
		if errors.As(err, &gwErr) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":     gwErr.Error(),
				"code":      "gateway_blocked",
				"interface": gwErr.Interface,
				"gateways":  gwErr.Gateways,
			})
			return
		}
		if errors.Is(err, dhcpserver.ErrPortConflict) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": err.Error(),
				"code":  "port_conflict",
			})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error(), "steps": steps})
		return
	}

	s.saveDHCPPrefs(req, body.AutoStart)
	go s.pollOnce(parentCtx)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"steps":  steps,
		"status": s.DHCP.Status(),
	})
}

func (s *Server) handleDHCPStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	if s.DHCP != nil {
		s.DHCP.Stop()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"status": s.dhcpStatus(),
	})
}

func (s *Server) handleDHCPSetupNIC(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	if s.DHCP == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "内置 DHCP 模块未初始化"})
		return
	}
	var body struct {
		Interface         string `json:"interface"`
		ServerIP          string `json:"server_ip"`
		SubnetMask        string `json:"subnet_mask"`
		ForceAllowGateway bool   `json:"force_allow_gateway"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请求 JSON 无效"})
		return
	}
	nic := strings.TrimSpace(body.Interface)
	if nic == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "请先选择直连网卡"})
		return
	}
	nics, err := s.DHCP.ListNICs()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "枚举网卡失败: " + err.Error()})
		return
	}
	var target *dhcpserver.NICInfo
	for i := range nics {
		if nics[i].Name == nic {
			target = &nics[i]
			break
		}
	}
	if target == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("未找到网卡 %q，请点击刷新重试", nic)})
		return
	}
	// 防误改办公/外网网卡：存在默认网关且未显式二次确认时 409 拦截
	if target.HasGateway && !body.ForceAllowGateway {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":     fmt.Sprintf("网卡 %q 存在默认网关（%s），疑似外网/办公网卡，已拦截配置", target.Name, strings.Join(target.Gateways, ", ")),
			"code":      "gateway_blocked",
			"interface": target.Name,
			"gateways":  target.Gateways,
		})
		return
	}
	ip := strings.TrimSpace(body.ServerIP)
	mask := strings.TrimSpace(body.SubnetMask)
	if ip == "" {
		ip = dhcpserver.DefaultServerIP
	}
	if mask == "" {
		mask = dhcpserver.DefaultSubnetMask
	}
	res := s.DHCP.SetupNIC(nic, ip, mask)
	if !res.OK {
		writeJSON(w, http.StatusBadRequest, res)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) dhcpStatus() dhcpserver.Status {
	if s.DHCP == nil {
		return dhcpserver.Status{Leases: []dhcpserver.LeaseInfo{}}
	}
	return s.DHCP.Status()
}

func (s *Server) handleDHCPClearLeases(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "仅支持 POST"})
		return
	}
	if s.DHCP == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "内置 DHCP 服务未初始化"})
		return
	}
	s.mu.RLock()
	busy := s.busy
	s.mu.RUnlock()
	if busy {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "当前正在执行写号/签发/收尾，禁止清空 DHCP 租约"})
		return
	}
	s.DHCP.ClearLeases()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"status": s.dhcpStatus(),
	})
}
