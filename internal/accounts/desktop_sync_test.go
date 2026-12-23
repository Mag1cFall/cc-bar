package accounts

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Mag1cFall/cc-bar/internal/providers"
	"github.com/google/uuid"
)

// writeSettingsJournal 按 Desktop 的格式写入尚未提交的设置日志
func writeSettingsJournal(t *testing.T, directory, data, base string) {
	t.Helper()
	digest := func(value string) string {
		sum := sha256.Sum256([]byte(value))
		return hex.EncodeToString(sum[:])
	}
	if err := providers.WriteBytes(filepath.Join(directory, "config.json.journal"), []byte(digest(data)+" "+digest(base)+" .\n"+data)); err != nil {
		t.Fatal(err)
	}
}

// TestDesktopSettingsJournal 验证退出后遗留的设置日志按 Desktop 规则提交，损坏或过期的日志不影响配置
func TestDesktopSettingsJournal(t *testing.T) {
	const base = `{"lastKnownAccountUuid":"first","oauth:tokenCacheV2":"old"}`
	const next = `{"lastKnownAccountUuid":"first","oauth:tokenCacheV2":"new"}`
	for _, test := range []struct {
		name, over, want string
		damage           func(string) error
	}{
		{"有效日志", base, "new", nil},
		{"基于其他配置的日志", `{}`, "old", nil},
		{"写入中断的日志", base, "old", func(path string) error { return os.Truncate(path, 150) }},
		{"空日志", base, "old", func(path string) error { return os.Truncate(path, 0) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			if err := providers.WriteBytes(filepath.Join(directory, "config.json"), []byte(base)); err != nil {
				t.Fatal(err)
			}
			writeSettingsJournal(t, directory, next, test.over)
			if test.damage != nil {
				if err := test.damage(filepath.Join(directory, "config.json.journal")); err != nil {
					t.Fatal(err)
				}
			}
			desktop := &desktopApp{Directory: directory, Executable: filepath.Join(directory, "claude.exe")}
			if err := desktop.close(t.Context()); err != nil {
				t.Fatal(err)
			}
			saved := t.TempDir()
			if err := saveDesktopSession(directory, saved); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(saved, "config.json"))
			if err != nil {
				t.Fatal(err)
			}
			var config map[string]string
			if err := json.Unmarshal(data, &config); err != nil || config["oauth:tokenCacheV2"] != test.want {
				t.Fatalf("保存的令牌=%q，期望 %q: %v", config["oauth:tokenCacheV2"], test.want, err)
			}
			if _, err := os.Stat(filepath.Join(directory, "config.json.journal")); !os.IsNotExist(err) {
				t.Fatal("处理后的日志仍留在 Desktop 目录")
			}
		})
	}
}

// TestDesktopRemoteSessionIsolation 验证共享会话时远程会话编号只属于原账号
func TestDesktopRemoteSessionIsolation(t *testing.T) {
	directory := t.TempDir()
	first := ClaudeProfile{ID: "first", AccountUUID: uuid.NewString(), OrganizationUUID: uuid.NewString(), DesktopSaved: true}
	second := ClaudeProfile{ID: "second", AccountUUID: uuid.NewString(), OrganizationUUID: uuid.NewString(), DesktopSaved: true}
	firstRoot, _ := desktopCodeDirectory(directory, first)
	secondRoot, _ := desktopCodeDirectory(directory, second)
	past := time.Now().Add(-time.Hour)
	for path, data := range map[string]string{
		filepath.Join(firstRoot, "local_new.json"):    `{"cliSessionId":"new","bridgeSessionIds":["session_first"],"createdAt":1791323238397123}`,
		filepath.Join(firstRoot, "local_both.json"):   `{"cliSessionId":"both","title":"latest","bridgeSessionIds":["session_first"]}`,
		filepath.Join(secondRoot, "local_both.json"):  `{"cliSessionId":"both","title":"old","bridgeSessionIds":["session_second"]}`,
		filepath.Join(firstRoot, "local_mixed.json"):  `{"cliSessionId":"mixed","bridgeSessionIds":["session_first"]}`,
		filepath.Join(secondRoot, "local_mixed.json"): `{"cliSessionId":"mixed","bridgeSessionIds":["session_first","session_second"]}`,
	} {
		if err := providers.WriteBytes(path, []byte(data)); err != nil {
			t.Fatal(err)
		}
		if filepath.Dir(path) == secondRoot {
			if err := os.Chtimes(path, past, past); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := syncDesktopCodeHistory(directory, second, []ClaudeProfile{first, second}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"local_new.json":   `{"cliSessionId":"new","createdAt":1791323238397123}`,
		"local_both.json":  `{"bridgeSessionIds":["session_second"],"cliSessionId":"both","title":"latest"}`,
		"local_mixed.json": `{"bridgeSessionIds":["session_second"],"cliSessionId":"mixed"}`,
	} {
		data, err := os.ReadFile(filepath.Join(secondRoot, name))
		if err != nil || string(data) != want {
			t.Errorf("%s = %s，期望 %s: %v", name, data, want, err)
		}
	}
	if data, _ := os.ReadFile(filepath.Join(firstRoot, "local_new.json")); string(data) != `{"cliSessionId":"new","bridgeSessionIds":["session_first"],"createdAt":1791323238397123}` {
		t.Errorf("原账号的会话被改动: %s", data)
	}
}

// TestDesktopScheduledTasks 验证计划任务随账号切换，删除会同步且各账号原有任务不丢失
func TestDesktopScheduledTasks(t *testing.T) {
	directory := t.TempDir()
	store := &Store{dataDir: t.TempDir()}
	first := ClaudeProfile{ID: "first", AccountUUID: uuid.NewString(), OrganizationUUID: uuid.NewString()}
	second := ClaudeProfile{ID: "second", AccountUUID: uuid.NewString(), OrganizationUUID: uuid.NewString()}
	path := func(profile ClaudeProfile) string {
		root, err := desktopCodeDirectory(directory, profile)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(root, "scheduled-tasks.json")
	}
	write := func(profile ClaudeProfile, data string) {
		t.Helper()
		if err := providers.WriteBytes(path(profile), []byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	check := func(profile ClaudeProfile, want ...string) {
		t.Helper()
		data, err := os.ReadFile(path(profile))
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			ScheduledTasks []struct {
				ID        string `json:"id"`
				LastRunAt string `json:"lastRunAt"`
			} `json:"scheduledTasks"`
		}
		if err := json.Unmarshal(data, &file); err != nil {
			t.Fatal(err)
		}
		got := []string{}
		for _, task := range file.ScheduledTasks {
			got = append(got, task.ID+task.LastRunAt)
		}
		if len(got) != len(want) {
			t.Fatalf("任务=%v，期望 %v", got, want)
		}
		for index := range want {
			if got[index] != want[index] {
				t.Fatalf("任务=%v，期望 %v", got, want)
			}
		}
	}
	sync := func(from, to ClaudeProfile) {
		t.Helper()
		if err := store.syncDesktopTasks(directory, from, to); err != nil {
			t.Fatal(err)
		}
	}
	write(first, `{"scheduledTasks":[{"id":"daily","lastRunAt":"@1"}],"recordedSkips":{}}`)
	write(second, `{"scheduledTasks":[{"id":"own"}]}`)
	sync(first, second)
	check(second, "daily@1", "own")
	write(second, `{"scheduledTasks":[{"id":"daily","lastRunAt":"@2"},{"id":"own"}]}`)
	sync(second, first)
	check(first, "daily@2", "own")
	write(first, `{"scheduledTasks":[{"id":"own"},{"id":"added"}]}`)
	sync(first, second)
	check(second, "own", "added")
	third := ClaudeProfile{ID: "third", AccountUUID: uuid.NewString(), OrganizationUUID: uuid.NewString()}
	write(third, `{"scheduledTasks":[{"id":"daily"},{"id":"third"}]}`)
	sync(second, third)
	check(third, "own", "added", "third")
	fresh := ClaudeProfile{ID: "fresh", AccountUUID: uuid.NewString(), OrganizationUUID: uuid.NewString()}
	write(fresh, `{"scheduledTasks":[]}`)
	sync(fresh, third)
	check(third, "own", "added", "third")
	sync(third, second)
	check(second, "own", "added", "third")
	retry := ClaudeProfile{ID: "retry", AccountUUID: uuid.NewString(), OrganizationUUID: uuid.NewString()}
	write(retry, `{"scheduledTasks":[{"id":"retry"}]}`)
	sync(second, retry)
	sync(second, retry)
	check(retry, "own", "added", "third", "retry")
	write(first, `{"scheduledTasks":`)
	if err := store.syncDesktopTasks(directory, first, second); err == nil {
		t.Fatal("损坏的任务文件被当作空列表同步")
	}
	check(second, "own", "added", "third")
}
