package app

import (
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Mag1cFall/cc-bar/internal/model"
	"github.com/Mag1cFall/cc-bar/internal/network"
	"github.com/Mag1cFall/cc-bar/internal/providers"
	"github.com/Mag1cFall/cc-bar/internal/usage"
	"github.com/fsnotify/fsnotify"
)

// SetIdle 在锁屏或熄屏时降低后台刷新频率
func (service *Service) SetIdle(idle bool) {
	service.idle.Store(idle)
	if !idle {
		service.RefreshQuotas()
	}
}

// SetPaused 在系统休眠时暂停后台任务
func (service *Service) SetPaused(paused bool) {
	service.paused.Store(paused)
	if !paused {
		service.dirty.Store(true)
		service.RefreshQuotas()
	}
}

func networkState() string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	active := []string{}
	for _, network := range interfaces {
		if network.Flags&net.FlagUp != 0 && network.Flags&net.FlagLoopback == 0 {
			active = append(active, network.Name)
		}
	}
	sort.Strings(active)
	return strings.Join(active, "|")
}

func (service *Service) schedule() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	lastQuota, lastUsage, lastForcedScan := time.Now(), time.Now(), time.Now()
	lastStatus := time.Time{}
	lastPrices := time.Time{}
	lastNetworkCheck := time.Now()
	previousNetwork := networkState()
	previousProxy, _ := network.ReadProxySettings()
	for {
		select {
		case <-service.ctx.Done():
			return
		case now := <-ticker.C:
			if service.paused.Load() {
				continue
			}
			service.mu.RLock()
			quotaInterval := time.Duration(service.settings.QuotaIntervalMinutes) * time.Minute
			usageInterval := time.Duration(service.settings.UsageIntervalMinutes) * time.Minute
			showStatus := service.settings.ShowServiceStatus
			service.mu.RUnlock()
			if service.idle.Load() {
				quotaInterval *= 4
				usageInterval *= 4
			}
			if now.Sub(lastNetworkCheck) >= 30*time.Second {
				lastNetworkCheck = now
				currentNetwork := networkState()
				if currentNetwork != previousNetwork && currentNetwork != "" {
					lastQuota = time.Time{}
				}
				previousNetwork = currentNetwork
				if proxy, err := network.ReadProxySettings(); err == nil && proxy != previousProxy {
					previousProxy = proxy
					lastQuota = time.Time{}
				}
			}
			if now.Sub(lastQuota) >= quotaInterval {
				lastQuota = now
				service.background(service.refresh)
			}
			if now.Sub(lastUsage) >= usageInterval && service.dirty.Swap(false) || now.Sub(lastForcedScan) >= 30*time.Minute {
				lastUsage = now
				lastForcedScan = now
				service.background(func() { _ = service.ScanUsage(service.ctx, false) })
			}
			if showStatus && now.Sub(lastStatus) >= 5*time.Minute {
				lastStatus = now
				service.background(service.refreshStatuses)
			}
			if now.Sub(lastPrices) >= 30*time.Minute {
				lastPrices = now
				service.background(func() {
					if err := service.usage.RefreshPricingIfNeeded(service.ctx); err != nil {
						service.logger.Debug("价格目录更新失败", "error", err)
					}
				})
			}
		}
	}
}

func (service *Service) refreshStatuses() {
	statuses, err := providers.Statuses(service.ctx)
	service.mu.Lock()
	for app := model.Codex; app <= model.CommandCode; app++ {
		if status, found := statuses[model.QuotaName(app)]; found {
			service.statuses[fmt.Sprint(app)] = status
		}
	}
	service.mu.Unlock()
	if err != nil {
		service.logger.Debug("服务状态刷新失败", "error", err)
	}
	service.changed()
}

var ignoredWatchDirs = map[string]bool{
	"debug": true, "todos": true, "file-history": true, "shell-snapshots": true,
	"plugins": true, "cache": true, "tmp": true, "log": true, "logs": true,
	"statsig": true, "ide": true, "downloads": true,
}

// isRelevantLogEvent 仅对日志或数据库源文件事件触发后台增量扫描
func isRelevantLogEvent(path string) bool {
	lower := strings.ToLower(filepath.Base(path))
	if strings.HasSuffix(lower, ".jsonl") ||
		strings.HasSuffix(lower, ".zstd") ||
		lower == "opencode.db" ||
		lower == "opencode.db-wal" ||
		lower == "opencode.db-shm" {
		return true
	}
	if (strings.HasSuffix(lower, ".db") || strings.HasSuffix(lower, ".db-wal")) &&
		strings.EqualFold(filepath.Base(filepath.Dir(path)), "conversations") {
		return true
	}
	return false
}

// watchBuffer 是每个监听目录的事件缓冲，溢出时由 watcher.Errors 触发扫描
var watchBuffer = fsnotify.WithBufferSize(4096)

func (service *Service) watchLogs() {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		service.logger.Warn("日志监听启动失败", "error", err)
		return
	}
	defer watcher.Close()
	roots := []string{
		filepath.Join(service.home, ".codex"),
		filepath.Join(service.home, ".claude"),
		filepath.Join(service.home, ".local", "share", "opencode"),
		filepath.Join(service.home, ".dsh", "sessions"),
		filepath.Join(service.home, ".pi"),
		filepath.Join(service.home, ".omp"),
	}
	for _, app := range []model.UsageApp{model.UsagePi, model.UsageOmp} {
		roots = append(roots, usage.SessionRoots(service.home, app)...)
	}
	roots = append(roots, usage.AntigravityRoots(service.home)...)
	// watchDirectory 须在事件循环之外调用，事件积压时 watcher.Add 会等待循环取走事件
	watchDirectory := func(root string) {
		parent := root
		for {
			if _, err := os.Stat(parent); err == nil {
				_ = watcher.AddWith(parent, watchBuffer)
				break
			} else if !os.IsNotExist(err) || filepath.Dir(parent) == parent {
				return
			}
			parent = filepath.Dir(parent)
		}
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return fs.SkipDir
			}
			if entry.IsDir() {
				if path != root && ignoredWatchDirs[strings.ToLower(entry.Name())] {
					return fs.SkipDir
				}
				_ = watcher.AddWith(path, watchBuffer)
			}
			return nil
		})
	}
	go func() {
		for _, root := range roots {
			watchDirectory(root)
		}
	}()
	for {
		select {
		case <-service.ctx.Done():
			return
		case event, open := <-watcher.Events:
			if !open {
				return
			}
			relevant := false
			for _, root := range roots {
				child, childErr := filepath.Rel(root, event.Name)
				parent, parentErr := filepath.Rel(event.Name, root)
				if childErr == nil && filepath.IsLocal(child) || parentErr == nil && filepath.IsLocal(parent) {
					relevant = true
					break
				}
			}
			if !relevant {
				continue
			}
			if event.Has(fsnotify.Remove) || event.Has(fsnotify.Rename) {
				if restoreErr := service.accounts.RestoreSharedDirectory(event.Name); restoreErr != nil {
					service.logger.Warn("Claude 共享记录目录重建失败", "path", event.Name, "error", restoreErr)
				}
			}
			if event.Has(fsnotify.Create) {
				if info, statErr := os.Stat(event.Name); statErr == nil && info.IsDir() {
					if !ignoredWatchDirs[strings.ToLower(filepath.Base(event.Name))] {
						go func() {
							watchDirectory(event.Name)
							service.dirty.Store(true)
						}()
					}
					continue
				}
			}
			if (event.Has(fsnotify.Write) || event.Has(fsnotify.Create) || event.Has(fsnotify.Rename) || event.Has(fsnotify.Remove)) && isRelevantLogEvent(event.Name) {
				service.dirty.Store(true)
			}
		case watchErr, open := <-watcher.Errors:
			if !open {
				return
			}
			service.logger.Debug("日志监听异常", "error", watchErr)
			service.dirty.Store(true)
		}
	}
}
