package network

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	winHTTP        = windows.NewLazySystemDLL("winhttp.dll")
	openHTTP       = winHTTP.NewProc("WinHttpOpen")
	closeHTTP      = winHTTP.NewProc("WinHttpCloseHandle")
	getConfig      = winHTTP.NewProc("WinHttpGetIEProxyConfigForCurrentUser")
	setCallback    = winHTTP.NewProc("WinHttpSetStatusCallback")
	createResolver = winHTTP.NewProc("WinHttpCreateProxyResolver")
	getProxy       = winHTTP.NewProc("WinHttpGetProxyForUrlEx")
	getResult      = winHTTP.NewProc("WinHttpGetProxyResult")
	freeResult     = winHTTP.NewProc("WinHttpFreeProxyResult")
	globalFree     = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalFree")
)

func init() {
	transport = newTransport(systemProxy)
}

type proxySettings struct {
	autoDetect             bool
	script, server, bypass string
}

// ReadProxySettings 读取当前网络连接的代理设置，供请求选路和后台变更检测共用
func ReadProxySettings() (proxySettings, error) {
	var cfg struct {
		autoDetect             uint32
		script, server, bypass *uint16
	}
	ok, _, err := getConfig.Call(uintptr(unsafe.Pointer(&cfg)))
	if ok == 0 {
		if err == windows.ERROR_FILE_NOT_FOUND {
			return proxySettings{}, nil
		}
		return proxySettings{}, fmt.Errorf("WinHttpGetIEProxyConfigForCurrentUser: %w", err)
	}
	defer globalFree.Call(uintptr(unsafe.Pointer(cfg.script)))
	defer globalFree.Call(uintptr(unsafe.Pointer(cfg.server)))
	defer globalFree.Call(uintptr(unsafe.Pointer(cfg.bypass)))
	return proxySettings{
		autoDetect: cfg.autoDetect != 0,
		script:     windows.UTF16PtrToString(cfg.script),
		server:     windows.UTF16PtrToString(cfg.server),
		bypass:     windows.UTF16PtrToString(cfg.bypass),
	}, nil
}

const (
	autoDetect    = 1
	configURL     = 2
	allowStatic   = 0x200
	allowCM       = 0x400
	requestError  = 0x00200000
	proxyComplete = 0x01000000
)

type autoProxyOptions struct {
	flags, autoDetectFlags   uint32
	autoConfigURL            *uint16
	reserved                 uintptr
	reservedFlags, autoLogon uint32
}

type asyncResult struct {
	result uintptr
	code   uint32
}

type proxyEntry struct {
	proxy, bypass, scheme uint32
	host                  *uint16
	port                  uint16
}

var (
	session = sync.OnceValues(openSession)
	nextID  atomic.Uintptr
	pending sync.Map
)

// openSession 复用进程级 WinHTTP 会话及其 PAC 缓存
func openSession() (uintptr, error) {
	const async = 0x10000000
	handle, _, err := openHTTP.Call(0, 1, 0, 0, async)
	if handle == 0 {
		return 0, fmt.Errorf("WinHttpOpen: %w", err)
	}
	previous, _, err := setCallback.Call(handle, windows.NewCallback(proxyCallback), requestError|proxyComplete, 0)
	if previous == ^uintptr(0) {
		closeHTTP.Call(handle)
		return 0, fmt.Errorf("WinHttpSetStatusCallback: %w", err)
	}
	return handle, nil
}

// proxyCallback 只传递完成状态，已取消请求的迟到回调不再投递
func proxyCallback(_ uintptr, id uintptr, status uint32, result *asyncResult, _ uint32) uintptr {
	if ch, ok := pending.LoadAndDelete(id); ok {
		var code windows.Errno
		if status == requestError {
			code = windows.Errno(result.code)
		}
		ch.(chan windows.Errno) <- code
	}
	return 0
}

func systemProxy(req *http.Request) (*url.URL, error) {
	cfg, err := ReadProxySettings()
	if err != nil {
		return nil, err
	}
	return cfg.resolve(req.Context(), req.URL.String())
}

// resolve 仅在系统开启自动检测时启用 WPAD，由 Windows 处理分协议代理、VPN 和例外
func (cfg proxySettings) resolve(ctx context.Context, address string) (*url.URL, error) {
	options := autoProxyOptions{flags: allowCM}
	if cfg.server != "" {
		options.flags |= allowStatic
	}
	if cfg.autoDetect {
		options.flags |= autoDetect
		options.autoDetectFlags = 1 | 2 // DHCP 和 DNS
	}
	if cfg.script != "" {
		options.flags |= configURL
		options.autoConfigURL = windows.StringToUTF16Ptr(cfg.script)
	}
	proxy, err := lookupProxy(ctx, address, &options)
	switch err {
	case windows.ERROR_NOT_FOUND:
		return nil, nil
	case windows.Errno(12166), windows.Errno(12167), windows.Errno(12177), // PAC 解析、下载或执行失败
		windows.Errno(12178), windows.Errno(12180): // 自动代理服务或自动检测失败
		if cfg.server == "" {
			return nil, nil
		}
	}
	return proxy, err
}

// lookupProxy 为每个请求创建独立解析器，请求取消时关闭句柄以中止解析
func lookupProxy(ctx context.Context, address string, options *autoProxyOptions) (*url.URL, error) {
	handle, err := session()
	if err != nil {
		return nil, err
	}
	target, err := windows.UTF16PtrFromString(address)
	if err != nil {
		return nil, err
	}
	var resolver uintptr
	code, _, _ := createResolver.Call(handle, uintptr(unsafe.Pointer(&resolver)))
	if code != 0 {
		return nil, windows.Errno(code)
	}
	defer closeHTTP.Call(resolver)

	id := nextID.Add(1)
	done := make(chan windows.Errno, 1)
	pending.Store(id, done)
	defer pending.Delete(id)
	code, _, _ = getProxy.Call(resolver, uintptr(unsafe.Pointer(target)), uintptr(unsafe.Pointer(options)), id)
	if windows.Errno(code) != windows.ERROR_IO_PENDING {
		return nil, windows.Errno(code)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case status := <-done:
		if status != 0 {
			return nil, status
		}
	}

	var result struct {
		count   uint32
		entries *proxyEntry
	}
	code, _, _ = getResult.Call(resolver, uintptr(unsafe.Pointer(&result)))
	if code != 0 {
		return nil, windows.Errno(code)
	}
	defer freeResult.Call(uintptr(unsafe.Pointer(&result)))
	return selectProxy(unsafe.Slice(result.entries, result.count))
}

// selectProxy 按系统顺序选取第一个支持的代理或直连项
func selectProxy(entries []proxyEntry) (*url.URL, error) {
	var parseErr error
	for _, entry := range entries {
		if entry.proxy == 0 {
			return nil, nil
		}
		host := windows.UTF16PtrToString(entry.host)
		var scheme string
		switch entry.scheme {
		case 1:
			scheme = "http"
		case 2:
			scheme = "https"
		case 4:
			// WinHTTP 把 PAC 的 SOCKS5 标记解析为 SOCKS 和带「5 」前缀的主机名
			scheme = "socks5"
			host = strings.TrimSpace(strings.TrimPrefix(host, "5 "))
		default:
			continue
		}
		proxy, err := url.Parse(fmt.Sprintf("%s://%s:%d", scheme, host, entry.port))
		if err == nil {
			return proxy, nil
		}
		parseErr = err
	}
	if parseErr != nil {
		return nil, parseErr
	}
	return nil, fmt.Errorf("WinHTTP 未返回可用的代理地址")
}
