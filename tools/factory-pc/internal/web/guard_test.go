package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGuardLocal(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := GuardLocal(next)

	cases := []struct {
		name    string
		method  string
		host    string
		headers map[string]string
		want    int
	}{
		{"同源页面写操作", http.MethodPost, "127.0.0.1:18090", map[string]string{"Origin": "http://127.0.0.1:18090", "Sec-Fetch-Site": "same-origin"}, http.StatusNoContent},
		{"localhost 读状态", http.MethodGet, "localhost:18090", nil, http.StatusNoContent},
		{"IPv6 回环", http.MethodGet, "[::1]:18090", nil, http.StatusNoContent},
		{"命令行客户端无 Origin", http.MethodPost, "127.0.0.1:18090", nil, http.StatusNoContent},
		{"DNS 重绑定域名", http.MethodGet, "evil.example:18090", nil, http.StatusForbidden},
		{"局域网地址", http.MethodGet, "192.168.1.20:18090", nil, http.StatusForbidden},
		{"跨站网页 POST", http.MethodPost, "127.0.0.1:18090", map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden},
		{"同站不同端口 POST", http.MethodPost, "localhost:18090", map[string]string{"Origin": "http://localhost:3000", "Sec-Fetch-Site": "same-site"}, http.StatusForbidden},
		{"仅带跨站标记", http.MethodPost, "127.0.0.1:18090", map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
		{"跨站 GET 只读放行", http.MethodGet, "127.0.0.1:18090", map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusNoContent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/api/provision", nil)
			req.Host = tc.host
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}
