package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestWatchDirectoryBurst 验证突发新建大量目录后监听仍有效，且覆盖新目录中的日志
func TestWatchDirectoryBurst(t *testing.T) {
	home := t.TempDir()
	projects := filepath.Join(home, ".claude", "projects")
	if err := os.MkdirAll(projects, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	service := &Service{home: home, ctx: ctx, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	stopped := make(chan struct{})
	go func() { defer close(stopped); service.watchLogs() }()
	written := func(path string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			service.dirty.Store(false)
			if err := os.WriteFile(path, []byte(time.Now().String()), 0600); err != nil {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond)
			if service.dirty.Load() {
				return
			}
		}
		t.Fatalf("写入 %s 后未触发扫描", filepath.Base(path))
	}
	written(filepath.Join(projects, "before.jsonl"))
	for index := range 300 {
		if err := os.Mkdir(filepath.Join(projects, fmt.Sprint(index)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	written(filepath.Join(projects, "after.jsonl"))
	written(filepath.Join(projects, "299", "nested.jsonl"))
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("退出时监听未停止")
	}
}
