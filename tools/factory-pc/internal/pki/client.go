package pki

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

// IssuedCertificate 为平台 POST /api/v3/pki/factory/sign 返回的证书载荷。
type IssuedCertificate struct {
	CertificatePEM string `json:"certificate_pem"`
	CAChainPEM     string `json:"ca_chain_pem"`
	CertificateSN  string `json:"certificate_sn"`
	ExpiresAtMs    int64  `json:"expires_at_ms"`
	NotAfter       string `json:"not_after"`
}

// ExpiresAtUTC 将证书过期时间统一格式化为 RFC3339 UTC 供台账记录。
func (c IssuedCertificate) ExpiresAtUTC() string {
	if c.ExpiresAtMs > 0 {
		return time.UnixMilli(c.ExpiresAtMs).UTC().Format(time.RFC3339)
	}
	return strings.TrimSpace(c.NotAfter)
}

// Client 直接由 PC 经 HTTPS 调用平台产测签发接口，令牌绝不离开 PC 内存。
type Client struct {
	URL        string
	HTTPClient *http.Client
}

// NewClient 创建 PKI 签发客户端；caPath 非空时追加信任自定义根 CA。
func NewClient(url, caPath string) (*Client, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if strings.TrimSpace(caPath) != "" {
		pemBytes, err := os.ReadFile(caPath)
		if err != nil {
			return nil, fmt.Errorf("读取 pki_ca_path 失败: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("pki_ca_path 不含有效 PEM 证书: %s", caPath)
		}
		tlsCfg.RootCAs = pool
	}
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	return &Client{
		URL: strings.TrimSpace(url),
		HTTPClient: &http.Client{
			Timeout: 20 * time.Second,
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment,
				// 域名与 IPv4 目标优先走 tcp4，避免双网卡 Windows 下触发无意义的 AAAA 解析超时。
				DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
					if network == "tcp" {
						if host, _, err := net.SplitHostPort(addr); err == nil {
							if ip := net.ParseIP(host); ip == nil || ip.To4() != nil {
								return dialer.DialContext(ctx, "tcp4", addr)
							}
						}
					}
					return dialer.DialContext(ctx, network, addr)
				},
				TLSClientConfig:       tlsCfg,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: 15 * time.Second,
				// 产线签发间隔常超 60s，网关/SLB 回收空闲连接会导致 Go POST 撞 EOF；
				// 禁用长连接复用可彻底消除陈旧连接断链（单次短连接开销仅几十毫秒）。
				DisableKeepAlives: true,
			},
		},
	}, nil
}

const maxSignAttempts = 3

func shouldRetryHTTPStatus(code int) bool {
	return code == http.StatusTooManyRequests || code >= 500
}

// FactorySign 在本地内存向板端 CSR JSON 注入 enroll_token 与 mac_addresses 后直调平台。
// 遇到网络抖动/超时/EOF 或平台 5xx/429 时自动退避重试（最多 3 次；平台同 CSR 签发幂等不重复扣配额）；
// 返回的错误已翻译为面向产线操作员的中文说明，且绝不包含 token 明文。
func (c *Client) FactorySign(ctx context.Context, csrJSON []byte, token string, macs []string) (IssuedCertificate, error) {
	if strings.TrimSpace(c.URL) == "" {
		return IssuedCertificate{}, errors.New("未配置发证平台地址（pki_url）")
	}
	if strings.TrimSpace(token) == "" {
		return IssuedCertificate{}, errors.New("未配置或未输入产测令牌（factory_token），请先在顶部输入当批令牌")
	}
	var payload map[string]any
	if err := json.Unmarshal(csrJSON, &payload); err != nil {
		return IssuedCertificate{}, fmt.Errorf("主板返回的 CSR JSON 格式无效: %w", err)
	}
	payload["enroll_token"] = strings.TrimSpace(token)
	var cleanMACs []string
	for _, m := range macs {
		if m = strings.TrimSpace(m); m != "" {
			cleanMACs = append(cleanMACs, m)
		}
	}
	if len(cleanMACs) > 0 {
		payload["mac_addresses"] = cleanMACs
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return IssuedCertificate{}, fmt.Errorf("序列化签发请求失败: %w", err)
	}

	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}

	backoffs := []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}
	var lastErr error
	for attempt := 1; attempt <= maxSignAttempts; attempt++ {
		if attempt > 1 {
			wait := backoffs[attempt-2]
			select {
			case <-ctx.Done():
				return IssuedCertificate{}, errors.New("签发请求已取消或超时，请重试")
			case <-time.After(wait):
			}
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
		if err != nil {
			return IssuedCertificate{}, fmt.Errorf("构造签发 HTTP 请求失败: %s", sanitizeToken(err.Error(), token))
		}
		req.Header.Set("Content-Type", "application/json")

		resp, err := httpClient.Do(req)
		if err != nil {
			safeErr := sanitizeToken(err.Error(), token)
			log.Printf("pki: 签发请求第 %d/%d 次失败（网络错误）: %s", attempt, maxSignAttempts, safeErr)
			lastErr = fmt.Errorf("无法连接发证平台（%s），请检查 PC 外网后重扫同一 SN 重试", safeErr)
			if ctx.Err() != nil {
				return IssuedCertificate{}, lastErr
			}
			continue
		}

		respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			safeErr := sanitizeToken(readErr.Error(), token)
			log.Printf("pki: 签发请求第 %d/%d 次读取响应失败: %s", attempt, maxSignAttempts, safeErr)
			lastErr = fmt.Errorf("读取平台响应失败（%s），请重试", safeErr)
			if ctx.Err() != nil {
				return IssuedCertificate{}, lastErr
			}
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			apiErr := errors.New(sanitizeToken(translateAPIError(resp.StatusCode, respBytes).Error(), token))
			if shouldRetryHTTPStatus(resp.StatusCode) && attempt < maxSignAttempts {
				log.Printf("pki: 签发请求第 %d/%d 次返回 HTTP %d，准备重试", attempt, maxSignAttempts, resp.StatusCode)
				lastErr = apiErr
				continue
			}
			return IssuedCertificate{}, apiErr
		}

		var out IssuedCertificate
		if err := json.Unmarshal(respBytes, &out); err != nil {
			return IssuedCertificate{}, fmt.Errorf("解析平台签发响应失败: %s", sanitizeToken(err.Error(), token))
		}
		if strings.TrimSpace(out.CertificatePEM) == "" {
			return IssuedCertificate{}, errors.New("平台签发响应缺少 certificate_pem")
		}
		return out, nil
	}
	return IssuedCertificate{}, lastErr
}

func sanitizeToken(msg, token string) string {
	tok := strings.TrimSpace(token)
	if tok == "" {
		return msg
	}
	return strings.ReplaceAll(msg, tok, "[REDACTED]")
}

func translateAPIError(status int, body []byte) error {
	var apiErr struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	_ = json.Unmarshal(body, &apiErr)
	detail := strings.TrimSpace(apiErr.Message)
	if detail == "" {
		detail = strings.TrimSpace(apiErr.Error)
	}
	code := strings.ToLower(strings.TrimSpace(apiErr.Code))

	switch {
	case status == http.StatusConflict || code == "conflict":
		return errors.New("密钥冲突（409）：该 SN 已用另一把私钥签发过证书，禁止重复签发，请核对主板与条码")
	case status == http.StatusUnauthorized || status == http.StatusForbidden || code == "unauthenticated":
		return errors.New("产测令牌校验失败（401/403）：令牌无效、已过期、已作废、配额耗尽或该 SN 不在批次白名单中")
	case status == http.StatusBadRequest || code == "invalid_request":
		if detail != "" {
			return fmt.Errorf("签发请求参数无效（400）：%s", detail)
		}
		return errors.New("签发请求参数无效（400），请检查 CSR 与 SN/MAC 格式")
	default:
		if detail != "" {
			return fmt.Errorf("平台签发失败（HTTP %d）：%s", status, detail)
		}
		return fmt.Errorf("平台签发失败（HTTP %d）", status)
	}
}
