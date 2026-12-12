package network

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

// TestProxyRouting 验证同一连接池跟随系统代理切换并保留环境代理与直连例外
func TestProxyRouting(t *testing.T) {
	for _, name := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "REQUEST_METHOD"} {
		t.Setenv(name, "")
	}
	system := &url.URL{Scheme: "http", Host: "127.0.0.1:7890"}
	var lookupErr error
	tr := newTransport(func(*http.Request) (*url.URL, error) {
		return system, lookupErr
	})
	check := func(address, want string) {
		t.Helper()
		proxy, err := tr.Proxy(httptest.NewRequest("GET", address, nil))
		if err != nil {
			t.Fatal(err)
		}
		var got string
		if proxy != nil {
			got = proxy.String()
		}
		if got != want {
			t.Fatalf("%s: 代理为 %q，期望 %q", address, got, want)
		}
	}

	const quota = "https://chatgpt.com/backend-api/wham/usage"
	check(quota, "http://127.0.0.1:7890")
	system = nil
	check(quota, "")
	system = &url.URL{Scheme: "http", Host: "127.0.0.1:8080"}
	t.Setenv("HTTP_PROXY", "http://proxy.test:3128")
	t.Setenv("NO_PROXY", "example.org")
	check(quota, "http://127.0.0.1:8080")
	check("http://example.com", "http://proxy.test:3128")
	system = nil
	lookupErr = errors.New("系统代理查询失败")
	check("https://api.example.org", "")
	check("https://127.0.0.1:8081", "")
	check("https://[::1]:8081", "")
	check("https://localhost", "")
	if _, err := tr.Proxy(httptest.NewRequest("GET", quota, nil)); !errors.Is(err, lookupErr) {
		t.Fatalf("代理查询错误未返回: %v", err)
	}
	t.Setenv("HTTPS_PROXY", "socks5://proxy.test:1080")
	check(quota, "socks5://proxy.test:1080")
	check("https://api.example.org", "")
}
