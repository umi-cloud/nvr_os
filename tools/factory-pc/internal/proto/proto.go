package proto

import (
	"encoding/json"

	"umi-factory-pc/internal/board"
)

const (
	DefaultAgentPort = 18080
	HeaderFactoryKey = "X-Factory-Key"

	PathStatus       = "/api/v1/status"
	PathSyncTime     = "/api/v1/sync-time"
	PathProvisionCSR = "/api/v1/provision-csr"
	PathCertInstall  = "/api/v1/cert-install"
	PathFinish       = "/api/v1/finish"
)

// ErrorResponse 统一错误返回体。
type ErrorResponse struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// StatusResponse 对应 GET /api/v1/status。
type StatusResponse struct {
	OK           bool               `json:"ok"`
	OSFamily     string             `json:"os_family"`
	Board        string             `json:"board"`
	MACCount     int                `json:"mac_count"`
	Stage        string             `json:"stage"`
	SN           string             `json:"sn"`
	BootNonce    string             `json:"boot_nonce"`
	UTCTime      string             `json:"utc_time"`
	FullPass     bool               `json:"full_pass"`
	Overall      string             `json:"overall"`
	Items        []board.ItemResult `json:"items"`
	QCRequired   bool               `json:"qc_required"`
	AgingFail    string             `json:"aging_fail,omitempty"`
	AgingScreen  string             `json:"aging_screen,omitempty"`
	AgingSummary string             `json:"aging_summary,omitempty"`
	CertVerified bool               `json:"cert_verified"`
	CertNote     string             `json:"cert_note,omitempty"`
}

// SyncTimeRequest 对应 POST /api/v1/sync-time。
type SyncTimeRequest struct {
	BootNonce  string `json:"boot_nonce"`
	UTCRFC3339 string `json:"utc_rfc3339"`
}

// SyncTimeResponse 对应 POST /api/v1/sync-time 响应。
type SyncTimeResponse struct {
	OK      bool   `json:"ok"`
	Synced  bool   `json:"synced"`
	UTCTime string `json:"utc_time"`
}

// ProvisionCSRRequest 对应 POST /api/v1/provision-csr。
type ProvisionCSRRequest struct {
	BootNonce     string `json:"boot_nonce"`
	ExpectedStage string `json:"expected_stage"`
	SN            string `json:"sn"`
	MAC1          string `json:"mac1"`
	MAC2          string `json:"mac2,omitempty"`
}

// ProvisionCSRResponse 对应 POST /api/v1/provision-csr 响应。
type ProvisionCSRResponse struct {
	OK          bool            `json:"ok"`
	Provisioned bool            `json:"provisioned"`
	CSR         json.RawMessage `json:"csr"`
}

// CertInstallRequest 对应 POST /api/v1/cert-install。
type CertInstallRequest struct {
	BootNonce      string `json:"boot_nonce"`
	ExpectedStage  string `json:"expected_stage"`
	SN             string `json:"sn"`
	CertificatePEM string `json:"certificate_pem"`
	CAChainPEM     string `json:"ca_chain_pem,omitempty"`
}

// CertInstallResponse 对应 POST /api/v1/cert-install 响应。
type CertInstallResponse struct {
	OK       bool   `json:"ok"`
	Verified bool   `json:"verified"`
	Stage    string `json:"stage"`
}

// FinishRequest 对应 POST /api/v1/finish。
type FinishRequest struct {
	BootNonce     string `json:"boot_nonce"`
	ExpectedStage string `json:"expected_stage"`
	Action        string `json:"action"` // none / poweroff / reboot
	QCConfirmed   bool   `json:"qc_confirmed"`
}

// FinishResponse 对应 POST /api/v1/finish 响应。
type FinishResponse struct {
	OK     bool   `json:"ok"`
	Stage  string `json:"stage"`
	Action string `json:"action"`
}
