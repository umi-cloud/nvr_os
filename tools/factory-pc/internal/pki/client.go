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
	return &Client{
		URL: strings.TrimSpace(url),
		HTTPClient: &http.Client{
			Timeout:   30 * time.Second,
			Transport: &http.Transport{TLSClientConfig: tlsCfg},
		},
	}, nil
}

// FactorySign 在本地内存向板端 CSR JSON 注入 enroll_token 与 mac_addresses 后直调平台。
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

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return IssuedCertificate{}, fmt.Errorf("构造签发 HTTP 请求失败: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return IssuedCertificate{}, errors.New("无法连接发证平台（网络超时或断开），请检查 PC 外网后重扫同一 SN 重试（--reuse 不扣配额）")
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return IssuedCertificate{}, fmt.Errorf("读取平台响应失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return IssuedCertificate{}, translateAPIError(resp.StatusCode, respBytes)
	}

	var out IssuedCertificate
	if err := json.Unmarshal(respBytes, &out); err != nil {
		return IssuedCertificate{}, fmt.Errorf("解析平台签发响应失败: %w", err)
	}
	if strings.TrimSpace(out.CertificatePEM) == "" {
		return IssuedCertificate{}, errors.New("平台签发响应缺少 certificate_pem")
	}
	return out, nil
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
