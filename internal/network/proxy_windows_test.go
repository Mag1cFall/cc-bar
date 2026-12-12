package network

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// TestWindowsPAC 通过真实 WinHTTP 解析本机 PAC，验证代理顺序、协议和脚本错误
func TestWindowsPAC(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ns-proxy-autoconfig")
		switch r.URL.Path {
		case "/broken.pac":
			io.WriteString(w, "function{")
		case "/missing.pac":
			http.NotFound(w, r)
		default:
			io.WriteString(w, `function FindProxyForURL(url, host) {
				if (host === "http.test") return "PROXY 127.0.0.1:7890; DIRECT";
				if (host === "tls.test") return "HTTPS secure.test:8443";
				if (host === "socks.test") return "SOCKS 127.0.0.1:1080; PROXY fallback.test:8080";
				return "DIRECT";
			}`)
		}
	}))
	defer server.Close()
	for _, tc := range []struct{ script, host, want string }{
		{"/proxy.pac", "http.test", "http://127.0.0.1:7890"},
		{"/proxy.pac", "tls.test", "https://secure.test:8443"},
		{"/proxy.pac", "socks.test", "socks5://127.0.0.1:1080"},
		{"/proxy.pac", "direct.test", ""},
		{"/broken.pac", "http.test", ""},
		{"/missing.pac", "http.test", ""},
	} {
		cfg := proxySettings{script: server.URL + tc.script}
		proxy, err := cfg.resolve(t.Context(), "https://"+tc.host+"/")
		if err != nil || proxy == nil && tc.want != "" || proxy != nil && proxy.String() != tc.want {
			t.Fatalf("%s %s: 代理 %v，期望 %q，错误 %v", tc.script, tc.host, proxy, tc.want, err)
		}
	}
}

// TestWindows10SOCKS5 复现 Windows 10 对 PAC 中 SOCKS5 和后续 HTTP 代理的原生解析结果
func TestWindows10SOCKS5(t *testing.T) {
	proxy, err := selectProxy([]proxyEntry{
		{proxy: 1, scheme: 4, host: windows.StringToUTF16Ptr("5 127.0.0.1"), port: 1080},
		{proxy: 1, scheme: 1, host: windows.StringToUTF16Ptr("fallback.test"), port: 8080},
	})
	if err != nil || proxy == nil || proxy.String() != "socks5://127.0.0.1:1080" {
		t.Fatalf("SOCKS5 首选项丢失: %v, %v", proxy, err)
	}
}

// TestCancelWindowsPAC 验证下载脚本途中取消请求无需等待 PAC 服务器响应
func TestCancelWindowsPAC(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		cancel()
		<-release
	}))
	defer server.Close()
	defer close(release)
	cfg := proxySettings{script: server.URL + "/slow.pac"}
	done := make(chan error, 1)
	go func() {
		_, err := cfg.resolve(ctx, "https://slow.test/")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消结果: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("取消请求后仍在等待 PAC 服务器")
	}
}
