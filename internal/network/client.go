package network

import (
	"net/http"
	"net/url"
	"time"

	"golang.org/x/net/http/httpproxy"
)

// NewClient 创建共享连接池并遵循代理设置的 HTTP 客户端
func NewClient(timeout time.Duration) *http.Client {
	return &http.Client{Transport: transport, Timeout: timeout}
}

// newTransport 优先使用对应协议的环境代理，否则按请求查询系统代理
func newTransport(lookup func(string) (string, error)) *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		cfg := httpproxy.FromEnvironment()
		if (req.URL.Scheme == "https" && cfg.HTTPSProxy == "") || (req.URL.Scheme == "http" && cfg.HTTPProxy == "") {
			proxy, err := lookup(req.URL.String())
			if err != nil {
				return nil, err
			}
			cfg.HTTPProxy, cfg.HTTPSProxy = proxy, proxy
		}
		return cfg.ProxyFunc()(req.URL)
	}
	return tr
}
