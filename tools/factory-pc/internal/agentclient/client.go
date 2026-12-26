package agentclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"factory-pc/internal/proto"
)

// APIError 表示板端 factory-agent 返回的结构化 HTTP 错误（如 409 Conflict）。
type APIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("%s（HTTP %d %s）", e.Message, e.StatusCode, e.Code)
	}
	return fmt.Sprintf("板端代理返回错误（HTTP %d %s）", e.StatusCode, e.Code)
}

// Agent 抽象板端 6 个固定产测 HTTP 接口，便于单测替换。
type Agent interface {
	Status(ctx context.Context, ip string) (proto.StatusResponse, error)
	SyncTime(ctx context.Context, ip string, req proto.SyncTimeRequest) (proto.SyncTimeResponse, error)
	ProvisionCSR(ctx context.Context, ip string, req proto.ProvisionCSRRequest) (proto.ProvisionCSRResponse, error)
	CertInstall(ctx context.Context, ip string, req proto.CertInstallRequest) (proto.CertInstallResponse, error)
	Finish(ctx context.Context, ip string, req proto.FinishRequest) (proto.FinishResponse, error)
	RunQC(ctx context.Context, ip string, req proto.QCRunRequest) (proto.QCRunResponse, error)
}

// HTTPClient 通过纯标准库 net/http 调用板端 factory-agent（零 SSH 依赖）。
type HTTPClient struct {
	Port       int
	FactoryKey string
	Client     *http.Client
}

func (c *HTTPClient) httpClient() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: 70 * time.Second}
}

func (c *HTTPClient) baseURL(ip string) string {
	port := c.Port
	if port <= 0 {
		port = proto.DefaultAgentPort
	}
	return "http://" + net.JoinHostPort(strings.TrimSpace(ip), fmt.Sprintf("%d", port))
}

func (c *HTTPClient) doJSON(ctx context.Context, method, url string, reqBody, respOut any) error {
	var body io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("序列化请求失败: %w", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return fmt.Errorf("构造请求失败: %w", err)
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if k := strings.TrimSpace(c.FactoryKey); k != "" {
		req.Header.Set(proto.HeaderFactoryKey, k)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("连接主板代理失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("读取主板代理响应失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var apiErr proto.ErrorResponse
		_ = json.Unmarshal(raw, &apiErr)
		return &APIError{
			StatusCode: resp.StatusCode,
			Code:       apiErr.Code,
			Message:    apiErr.Message,
		}
	}
	if respOut != nil {
		if err := json.Unmarshal(raw, respOut); err != nil {
			return fmt.Errorf("解析主板代理响应失败: %w", err)
		}
	}
	return nil
}

func (c *HTTPClient) Status(ctx context.Context, ip string) (proto.StatusResponse, error) {
	var out proto.StatusResponse
	err := c.doJSON(ctx, http.MethodGet, c.baseURL(ip)+proto.PathStatus, nil, &out)
	return out, err
}

func (c *HTTPClient) SyncTime(ctx context.Context, ip string, req proto.SyncTimeRequest) (proto.SyncTimeResponse, error) {
	var out proto.SyncTimeResponse
	err := c.doJSON(ctx, http.MethodPost, c.baseURL(ip)+proto.PathSyncTime, req, &out)
	return out, err
}

func (c *HTTPClient) ProvisionCSR(ctx context.Context, ip string, req proto.ProvisionCSRRequest) (proto.ProvisionCSRResponse, error) {
	var out proto.ProvisionCSRResponse
	err := c.doJSON(ctx, http.MethodPost, c.baseURL(ip)+proto.PathProvisionCSR, req, &out)
	return out, err
}

func (c *HTTPClient) CertInstall(ctx context.Context, ip string, req proto.CertInstallRequest) (proto.CertInstallResponse, error) {
	var out proto.CertInstallResponse
	err := c.doJSON(ctx, http.MethodPost, c.baseURL(ip)+proto.PathCertInstall, req, &out)
	return out, err
}

func (c *HTTPClient) Finish(ctx context.Context, ip string, req proto.FinishRequest) (proto.FinishResponse, error) {
	var out proto.FinishResponse
	err := c.doJSON(ctx, http.MethodPost, c.baseURL(ip)+proto.PathFinish, req, &out)
	return out, err
}

func (c *HTTPClient) RunQC(ctx context.Context, ip string, req proto.QCRunRequest) (proto.QCRunResponse, error) {
	var out proto.QCRunResponse
	err := c.doJSON(ctx, http.MethodPost, c.baseURL(ip)+proto.PathQCRun, req, &out)
	return out, err
}

// Discover 发现运行 factory-agent 的主板 IP：优先返回 targetIP，否则扫描 scanCIDRs 端口并核验 /api/v1/status。
func Discover(ctx context.Context, targetIP string, scanCIDRs []string, port int, factoryKey string) ([]string, error) {
	return DiscoverWithPriority(ctx, targetIP, nil, scanCIDRs, port, factoryKey)
}

// DiscoverWithPriority 优先探测 priorityIPs（例如内置 DHCP 活跃租约 IP，实现秒级上线），
// 同时合并扫描 scanCIDRs 中的其余地址并去重返回。
func DiscoverWithPriority(ctx context.Context, targetIP string, priorityIPs []string, scanCIDRs []string, port int, factoryKey string) ([]string, error) {
	if ip := strings.TrimSpace(targetIP); ip != "" {
		return []string{ip}, nil
	}
	statuses, err := DiscoverStatusesWithPriority(ctx, "", priorityIPs, scanCIDRs, port, factoryKey)
	if err != nil {
		return nil, err
	}
	found := make([]string, 0, len(statuses))
	for ip := range statuses {
		found = append(found, ip)
	}
	sort.Strings(found)
	return found, nil
}

// DiscoverStatusesWithPriority 探测 priorityIPs 与 scanCIDRs 并返回每个在线主板的 StatusResponse，
// 供调用方直接复用，避免对满载老化板重复请求第二遍 /api/v1/status。
// TCP 端口探测保持 250ms 快速跳过空 IP；TCP 连通后 HTTP 状态查询放宽至 6s 以兼容满载老化板。
func DiscoverStatusesWithPriority(ctx context.Context, targetIP string, priorityIPs []string, scanCIDRs []string, port int, factoryKey string) (map[string]proto.StatusResponse, error) {
	if ip := strings.TrimSpace(targetIP); ip != "" {
		return nil, nil
	}
	if len(priorityIPs) == 0 && len(scanCIDRs) == 0 {
		return nil, errors.New("未配置 target_ip 或 scan_cidrs")
	}
	if port <= 0 {
		port = proto.DefaultAgentPort
	}
	seen := make(map[string]struct{}, len(priorityIPs)+256)
	var candidates []string
	for _, raw := range priorityIPs {
		ip := strings.TrimSpace(raw)
		if ip == "" {
			continue
		}
		if _, ok := seen[ip]; !ok {
			seen[ip] = struct{}{}
			candidates = append(candidates, ip)
		}
	}
	for _, cidr := range scanCIDRs {
		ips, err := expandCIDR(strings.TrimSpace(cidr))
		if err != nil {
			return nil, err
		}
		for _, ip := range ips {
			if _, ok := seen[ip]; !ok {
				seen[ip] = struct{}{}
				candidates = append(candidates, ip)
			}
		}
	}

	probeClient := &HTTPClient{
		Port:       port,
		FactoryKey: factoryKey,
		Client: &http.Client{
			Timeout: 6 * time.Second,
			// 禁用扫描探测长连接复用，避免产线高频换板在全局连接池残留半开 socket
			Transport: &http.Transport{
				DisableKeepAlives: true,
			},
		},
	}

	const maxWorkers = 64
	sem := make(chan struct{}, maxWorkers)
	var mu sync.Mutex
	found := make(map[string]proto.StatusResponse)
	var wg sync.WaitGroup
	for _, ip := range candidates {
		ip := ip
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			d := net.Dialer{Timeout: 250 * time.Millisecond}
			conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(ip, fmt.Sprintf("%d", port)))
			if err != nil {
				return
			}
			_ = conn.Close()
			if st, err := probeClient.Status(ctx, ip); err == nil && st.OK {
				mu.Lock()
				found[ip] = st
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return found, nil
}

func expandCIDR(cidr string) ([]string, error) {
	ip, ipNet, err := net.ParseCIDR(cidr)
	if err != nil {
		return nil, fmt.Errorf("无效网段 %q: %w", cidr, err)
	}
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, fmt.Errorf("仅支持 IPv4 网段扫描: %q", cidr)
	}
	ones, bits := ipNet.Mask.Size()
	if bits-ones > 10 {
		return nil, fmt.Errorf("网段 %q 过大（最多支持 /22 及以上子网）", cidr)
	}
	var out []string
	for cur := ip4.Mask(ipNet.Mask); ipNet.Contains(cur); incIP(cur) {
		out = append(out, cur.String())
	}
	if len(out) > 2 {
		out = out[1 : len(out)-1]
	}
	return out, nil
}

func incIP(ip net.IP) {
	for i := len(ip) - 1; i >= 0; i-- {
		ip[i]++
		if ip[i] != 0 {
			break
		}
	}
}
