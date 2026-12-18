package web

import (
	"net"
	"net/http"
	"strings"
)

// GuardLocal 挡住经浏览器发起的跨站请求。工装只监听回环，但操作员电脑上打开的任意网页
// 仍能向 127.0.0.1 发 POST（写号、清空号池、改网卡），或借 DNS 重绑定冒充本机域名访问接口。
// Host 必须是回环地址；写操作带 Origin 时须与 Host 同源，带 Sec-Fetch-Site 时须同源。
// 不带这两个头的命令行客户端（curl、产测脚本）照常放行。
func GuardLocal(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "仅允许通过本机回环地址访问"})
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && !isSameOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "拒绝跨站请求"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopbackHost(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isSameOrigin(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origin := r.Header.Get("Origin")
	return origin == "" || strings.EqualFold(origin, "http://"+r.Host)
}
