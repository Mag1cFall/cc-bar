package app

import (
	"encoding/json"
	"io"
	"log/slog"
	"testing"

	"github.com/Mag1cFall/cc-bar/internal/model"
)

// TestSavedSettings 验证现有设置读取及新来源默认值
func TestSavedSettings(t *testing.T) {
	settings := model.DefaultSettings()
	data := []byte(`{"Providers":{"Codex":{"Enabled":true,"MenuBar":true},"Claude":{"Enabled":false}},"UsageVisibility":{"Pi":true},"LaunchAtLogin":true}`)
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	if !settings.Providers[model.Codex].Enabled || settings.Providers[model.Claude].Enabled || !settings.UsageVisibility[model.UsagePi] || !settings.UsageVisibility[model.UsageOmp] || !settings.UsageVisibility[model.UsageAntigravity] {
		t.Fatalf("设置读取错误: %+v", settings)
	}
	disabled := model.DefaultSettings()
	if err := json.Unmarshal([]byte(`{"UsageVisibility":{"Antigravity":false}}`), &disabled); err != nil {
		t.Fatal(err)
	}
	if disabled.UsageVisibility[model.UsageAntigravity] {
		t.Fatalf("显式关闭 Antigravity 用量统计未生效: %+v", disabled.UsageVisibility)
	}
	copy := cloneSettings(settings)
	copy.UsageVisibility[model.UsagePi] = false
	if !settings.UsageVisibility[model.UsagePi] {
		t.Fatal("设置快照改变了原始值")
	}
}

// TestHudPosition 验证用旧快照保存设置时保留悬浮窗的最新位置
func TestHudPosition(t *testing.T) {
	service, err := New(t.TempDir(), t.TempDir(), "0.0.0", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer service.Stop()
	stale := cloneSettings(service.settings)
	if err := service.SetHudPosition(120, 240); err != nil {
		t.Fatal(err)
	}
	if err := service.SaveSettings(stale); err != nil {
		t.Fatal(err)
	}
	if saved := service.settings; saved.HudLeft == nil || saved.HudTop == nil || *saved.HudLeft != 120 || *saved.HudTop != 240 {
		t.Fatalf("悬浮窗位置丢失: %v %v", saved.HudLeft, saved.HudTop)
	}
}
