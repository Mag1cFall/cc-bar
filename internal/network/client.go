package network

import (
	"cmp"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/net/http/httpproxy"
)

var transport = http.DefaultTransport

// NewClient 创建共享连接池并遵循代理设置的 HTTP 客户端
func NewClient(timeout time.Duration) *http.Client {
	return &http.Client{Transport: transport, Timeout: timeout}
}

// newTransport 优先使用对应协议的环境代理，否则按请求查询系统代理
func newTransport(lookup func(*http.Request) (*url.URL, error)) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		cfg := httpproxy.FromEnvironment()
		// 用系统代理占位，让 Go 先排除 NO_PROXY 和回环地址
		cfg.HTTPProxy = cmp.Or(cfg.HTTPProxy, "system://proxy")
		cfg.HTTPSProxy = cmp.Or(cfg.HTTPSProxy, "system://proxy")
		proxy, err := cfg.ProxyFunc()(req.URL)
		if proxy != nil && proxy.Scheme == "system" {
			return lookup(req)
		}
		return proxy, err
	}
	return tr
}
