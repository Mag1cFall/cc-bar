package desktop

import (
	"strings"

	"golang.org/x/sys/windows"
)

// ReportStartupError 在网页初始化失败时显示原生错误
func ReportStartupError(err error) {
	text := "CCBar 启动失败\n\n" + err.Error() + "\n\n日志：%LOCALAPPDATA%\\CCBar\\Logs\\ccbar.log"
	showMessage(text, windows.MB_OK|windows.MB_ICONERROR)
}

// showMessage 在前台显示原生对话框并返回所选按钮
func showMessage(text string, style uint32) int32 {
	message, _ := windows.UTF16PtrFromString(strings.ReplaceAll(text, "\x00", ""))
	title, _ := windows.UTF16PtrFromString("CCBar")
	choice, _ := windows.MessageBox(0, message, title, style|windows.MB_SETFOREGROUND)
	return choice
}
