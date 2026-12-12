package network

import (
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	transport       = newTransport(systemProxy)
	winHTTP         = windows.NewLazySystemDLL("winhttp.dll")
	winHTTPOpen     = winHTTP.NewProc("WinHttpOpen")
	winHTTPClose    = winHTTP.NewProc("WinHttpCloseHandle")
	winHTTPGetProxy = winHTTP.NewProc("WinHttpGetProxyForUrl")
	globalFree      = windows.NewLazySystemDLL("kernel32.dll").NewProc("GlobalFree")
)

const (
	accessNoProxy   = 1
	allowAutoConfig = 0x100
	allowStatic     = 0x200
)

type autoProxyOptions struct {
	flags, autoDetectFlags   uint32
	autoConfigURL            *uint16
	reserved                 uintptr
	reservedFlags, autoLogon uint32
}

type proxyInfo struct {
	accessType    uint32
	proxy, bypass *uint16
}

// systemProxy 通过 WinHTTP 按目标 URL 解析当前用户的代理、配置脚本和例外规则
func systemProxy(address string) (string, error) {
	target, err := windows.UTF16PtrFromString(address)
	if err != nil {
		return "", err
	}
	session, _, err := winHTTPOpen.Call(0, accessNoProxy, 0, 0, 0)
	if session == 0 {
		return "", fmt.Errorf("WinHttpOpen: %w", err)
	}
	defer winHTTPClose.Call(session)

	options := autoProxyOptions{flags: allowAutoConfig | allowStatic}
	var info proxyInfo
	ok, _, err := winHTTPGetProxy.Call(session, uintptr(unsafe.Pointer(target)),
		uintptr(unsafe.Pointer(&options)), uintptr(unsafe.Pointer(&info)))
	if ok == 0 {
		if err == windows.ERROR_NOT_FOUND {
			return "", nil
		}
		return "", fmt.Errorf("WinHttpGetProxyForUrl: %w", err)
	}
	defer globalFree.Call(uintptr(unsafe.Pointer(info.proxy)))
	defer globalFree.Call(uintptr(unsafe.Pointer(info.bypass)))
	if info.accessType == accessNoProxy {
		return "", nil
	}
	first, _, _ := strings.Cut(windows.UTF16PtrToString(info.proxy), ";")
	return strings.TrimSpace(first), nil
}
