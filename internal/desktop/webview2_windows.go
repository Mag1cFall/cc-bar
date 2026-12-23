package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/Mag1cFall/cc-bar/internal/network"
	"golang.org/x/sys/windows"
)

// webview2URL 是微软 WebView2 Evergreen 引导程序的官方地址
const webview2URL = "https://go.microsoft.com/fwlink/p/?LinkId=2124703"

const idOK = 1

var errWebView2Missing = errors.New("CCBar 的界面需要 Microsoft Edge WebView2 运行时，请从微软官方地址安装后重新打开：\n" + webview2URL)

// ensureWebView2 在系统缺少运行时时询问并从微软下载安装
func ensureWebView2(installed func() bool, confirm func(string) bool, address string) error {
	if installed() {
		return nil
	}
	if !confirm("CCBar 的界面需要 Microsoft Edge WebView2 运行时，此电脑尚未安装。\n\n点击「确定」从微软下载并安装，完成后自动打开 CCBar。\n\nCCBar needs the Microsoft Edge WebView2 Runtime. Press OK to download and install it from Microsoft.") {
		return errWebView2Missing
	}
	if err := installWebView2(address); err != nil {
		return errors.Join(errWebView2Missing, err)
	}
	if !installed() {
		return errWebView2Missing
	}
	return nil
}

// removeBundledRuntime 清理 0.1.8 及更早版本释放的内置运行库及其界面缓存
//
// 须在取得单实例锁之后调用，避免删除仍在运行的旧版所用文件
func removeBundledRuntime(dataDirectory string) {
	runtimes := filepath.Join(dataDirectory, "Runtime")
	if _, err := os.Lstat(runtimes); err != nil {
		return
	}
	_ = os.RemoveAll(filepath.Join(dataDirectory, "WebView2"))
	_ = os.RemoveAll(runtimes)
}

func confirmMessage(text string) bool {
	return showMessage(text, windows.MB_OKCANCEL|windows.MB_ICONINFORMATION) == idOK
}

// installWebView2 下载引导程序并以当前用户权限运行，进度由微软安装窗口显示
func installWebView2(address string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	response, err := network.NewClient(0).Do(request)
	if err != nil {
		return fmt.Errorf("下载 WebView2: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("下载 WebView2: HTTP %d", response.StatusCode)
	}
	directory, err := os.MkdirTemp("", "ccbar-webview2-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	path := filepath.Join(directory, "MicrosoftEdgeWebview2Setup.exe")
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	_, err = io.Copy(file, response.Body)
	if err = errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("下载 WebView2: %w", err)
	}
	if err := exec.Command(path, "/install").Run(); err != nil {
		return fmt.Errorf("安装 WebView2: %w", err)
	}
	return nil
}
