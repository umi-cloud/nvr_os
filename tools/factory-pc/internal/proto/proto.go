package proto

import (
	"encoding/json"

	"factory-pc/internal/board"
)

const (
	DefaultAgentPort = 18080
	HeaderFactoryKey = "X-Factory-Key"

	PathStatus       = "/api/v1/status"
	PathSyncTime     = "/api/v1/sync-time"
	PathProvisionCSR = "/api/v1/provision-csr"
	PathCertInstall  = "/api/v1/cert-install"
	PathFinish       = "/api/v1/finish"
	PathQCRun        = "/api/v1/qc/run"
	PathAgingReset   = "/api/v1/aging/reset"
)

// ErrorResponse 统一错误返回体。
type ErrorResponse struct {
	OK      bool   `json:"ok"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Capabilities 描述板级产测能力（来自 /etc/nvr/factory-board.yaml），彻底替代板型名与 OS 字符串特判。
type Capabilities struct {
	MACCount        int    `json:"mac_count"`
	SNPrefix        string `json:"sn_prefix,omitempty"`
	ManualQCConfirm bool   `json:"manual_qc_confirm"`
	QCTimeoutSec    int    `json:"qc_timeout_sec"`
	AutoFinish      bool   `json:"auto_finish"`
	HasDisplay      bool   `json:"has_display"`
	HasRTCBattery   bool   `json:"has_rtc_battery"`
}

// NICLinkInfo 为单张物理网卡的实时链路信息（供组装终检核对网口连线）。
type NICLinkInfo struct {
	Name      string `json:"name"`
	MAC       string `json:"mac,omitempty"`
	Carrier   bool   `json:"carrier"`
	SpeedMbps int    `json:"speed_mbps,omitempty"`
	IPv4      string `json:"ipv4,omitempty"`
}

// DeviceInfo 为主板硬件与系统基础信息。
type DeviceInfo struct {
	Kernel     string        `json:"kernel,omitempty"`
	FWVersion  string        `json:"fw_version,omitempty"`
	Slot       string        `json:"slot,omitempty"`
	ChipSerial string        `json:"chip_serial,omitempty"`
	UptimeS    int64         `json:"uptime_s"`
	TempC      int           `json:"temp_c"`
	MemTotalMB int           `json:"mem_total_mb"`
	MACs       []string      `json:"macs,omitempty"`
	NICLinks   []NICLinkInfo `json:"nic_links,omitempty"`
}

// AgingLoad 为单路老化负载状态（ddr1/ddr2/ddr3/npu/venc 等）。
type AgingLoad struct {
	Name    string `json:"name"`
	Rounds  int    `json:"rounds"`
	Status  string `json:"status"` // running / pass / fail
	Message string `json:"message,omitempty"`
}

// AgingFailLoad 对应 /userdata/.factory-ctl-aging-fail.json 中 loads 映射的单路结构。
type AgingFailLoad struct {
	Rounds int    `json:"rounds"`
	Status string `json:"status"`
	Err    string `json:"err,omitempty"`
}

// AgingFailDoc 为统一持久化老化失败文档 /userdata/.factory-ctl-aging-fail.json（双 OS 同源）。
type AgingFailDoc struct {
	FinishedAt string                   `json:"finished_at"`
	ElapsedS   int                      `json:"elapsed_s"`
	TargetS    int                      `json:"target_s"`
	Reason     string                   `json:"reason"`
	MaxTempC   int                      `json:"max_temp_c"`
	LimitTempC int                      `json:"limit_temp_c,omitempty"`
	Loads      map[string]AgingFailLoad `json:"loads,omitempty"`
}

// AgingStatus 为统一老化遥测与结论结构。
type AgingStatus struct {
	Status     string      `json:"status"` // idle / running / pass / fail
	ElapsedS   int         `json:"elapsed_s"`
	TargetS    int         `json:"target_s"`
	TempC      int         `json:"temp_c"`
	MaxTempC   int         `json:"max_temp_c"`
	LimitTempC int         `json:"limit_temp_c"`
	Loads      []AgingLoad `json:"loads,omitempty"`
	FailReason string      `json:"fail_reason,omitempty"`
	FinishedAt string      `json:"finished_at,omitempty"`
}

// QCItem 为单条整机终检（QC）单项结果。
type QCItem struct {
	Name   string `json:"name"`
	Status string `json:"status"` // pass / fail / pending / skip
	Detail string `json:"detail,omitempty"`
}

// QCPassDoc 对应 tmpfs /run/factory-ctl/qc-pass.json（绑定本轮启动 boot_id 与设备 SN）。
type QCPassDoc struct {
	Status string `json:"status"`
	SN     string `json:"sn"`
	BootID string `json:"boot_id"`
	TS     string `json:"ts"`
}

// QCFailDoc 对应持久化 /userdata/.factory-ctl-qc-fail.json（简明摘要，防大屏截断）。
type QCFailDoc struct {
	TS          string   `json:"ts"`
	Reason      string   `json:"reason"`
	FailedItems []string `json:"failed_items,omitempty"`
}

// QCStatus 为统一整机终检（QC）状态（/run/factory-ctl/qc.json + /run/factory-ctl/qc-pass.json）。
type QCStatus struct {
	State     string   `json:"state"` // "" / running / pass / fail / timeout
	Passed    bool     `json:"passed"`
	SNMatch   bool     `json:"sn_match"`
	BootID    string   `json:"boot_id,omitempty"`
	BootMatch bool     `json:"boot_match"`
	Items     []QCItem `json:"items,omitempty"`
	ElapsedMs int64    `json:"elapsed_ms,omitempty"`
	UpdatedAt string   `json:"updated_at,omitempty"`
}

// StatusResponse 对应 GET /api/v1/status。
type StatusResponse struct {
	OK           bool               `json:"ok"`
	OSFamily     string             `json:"os_family"`
	Board        string             `json:"board"`
	MACCount     int                `json:"mac_count"`
	Capabilities Capabilities       `json:"capabilities"`
	BootID       string             `json:"boot_id,omitempty"`
	Stage        string             `json:"stage"`
	SN           string             `json:"sn"`
	MAC1         string             `json:"mac1,omitempty"`
	MAC2         string             `json:"mac2,omitempty"`
	BootNonce    string             `json:"boot_nonce"`
	UTCTime      string             `json:"utc_time"`
	Device       DeviceInfo         `json:"device"`
	FullPass     bool               `json:"full_pass"`
	Overall      string             `json:"overall"`
	Items        []board.ItemResult `json:"items"`
	Aging        AgingStatus        `json:"aging"`
	QC           QCStatus           `json:"qc"`
	QCRequired   bool               `json:"qc_required"`
	QCFail       string             `json:"qc_fail,omitempty"`
	AgingFail    string             `json:"aging_fail,omitempty"`
	AgingScreen  string             `json:"aging_screen,omitempty"`
	AgingSummary string             `json:"aging_summary,omitempty"`
	RecentLog    string             `json:"recent_log,omitempty"`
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

// QCRunRequest 对应 POST /api/v1/qc/run。
type QCRunRequest struct {
	BootNonce     string `json:"boot_nonce"`
	ExpectedStage string `json:"expected_stage"`
}

// QCRunResponse 对应 POST /api/v1/qc/run 响应。
type QCRunResponse struct {
	OK      bool   `json:"ok"`
	State   string `json:"state"` // "running"
	Started bool   `json:"started,omitempty"`
	Message string `json:"message,omitempty"`
}

// AgingResetRequest 对应 POST /api/v1/aging/reset（受控返修：清理老化失败状态并可选重启重跑）。
type AgingResetRequest struct {
	BootNonce     string `json:"boot_nonce"`
	ExpectedStage string `json:"expected_stage,omitempty"`
	Reboot        bool   `json:"reboot"`
	Reason        string `json:"reason,omitempty"`
}

// AgingResetResponse 对应 POST /api/v1/aging/reset 响应。
type AgingResetResponse struct {
	OK            bool   `json:"ok"`
	Stage         string `json:"stage"`
	Action        string `json:"action"` // "reboot" / "none"
	ClearedReason string `json:"cleared_reason,omitempty"`
}
