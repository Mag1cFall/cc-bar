package desktop

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain 让测试程序自身充当安装引导程序
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "/install" {
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestEnsureWebView2 验证缺少运行时后的取消、下载失败、损坏文件与安装结果
func TestEnsureWebView2(t *testing.T) {
	temporary := t.TempDir()
	t.Setenv("TMP", temporary)
	t.Setenv("TEMP", temporary)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/setup":
			http.ServeFile(writer, request, executable)
		case "/broken":
			_, _ = writer.Write([]byte("not an executable"))
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	for _, test := range []struct {
		name, path     string
		accept         bool
		before, after  bool
		asked, succeed bool
	}{
		{"已安装", "/missing", true, true, true, false, true},
		{"取消安装", "/setup", false, false, true, true, false},
		{"下载失败", "/missing", true, false, true, true, false},
		{"文件损坏", "/broken", true, false, true, true, false},
		{"安装后仍缺失", "/setup", true, false, false, true, false},
		{"安装成功", "/setup", true, false, true, true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			checks, asked := 0, false
			err := ensureWebView2(func() bool {
				checks++
				if checks == 1 {
					return test.before
				}
				return test.after
			}, func(string) bool { asked = true; return test.accept }, server.URL+test.path)
			if asked != test.asked || (err == nil) != test.succeed {
				t.Fatalf("asked=%v err=%v", asked, err)
			}
			if err != nil && !strings.Contains(err.Error(), webview2URL) {
				t.Fatalf("失败提示缺少官方下载地址: %v", err)
			}
			if left, _ := filepath.Glob(filepath.Join(temporary, "ccbar-webview2-*")); len(left) > 0 {
				t.Fatalf("安装文件未清理: %v", left)
			}
		})
	}
}
