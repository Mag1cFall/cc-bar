package accounts

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Mag1cFall/cc-bar/internal/providers"
	"github.com/google/uuid"
)

// desktopCodeDirectory 定位账号的原生 Code 记录目录
func desktopCodeDirectory(directory string, profile ClaudeProfile) (string, error) {
	for _, identity := range []string{profile.AccountUUID, profile.OrganizationUUID} {
		if _, err := uuid.Parse(identity); err != nil {
			return "", errors.New("Desktop 账号或组织标识有误")
		}
	}
	root, err := resolveDirectory(directory)
	if err != nil {
		return "", err
	}
	for _, part := range []string{"claude-code-sessions", profile.AccountUUID, profile.OrganizationUUID} {
		root = filepath.Join(root, part)
		info, err := os.Lstat(root)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return "", errors.New("Desktop Code 记录目录包含链接或非目录文件")
		}
	}
	return root, nil
}

// syncDesktopCodeHistory 将最新本地会话与删除标记同步到所选账号
func syncDesktopCodeHistory(directory string, selected ClaudeProfile, profiles []ClaudeProfile) error {
	target, err := desktopCodeDirectory(directory, selected)
	if err != nil {
		return err
	}
	files := map[string]os.FileInfo{}
	sources := map[string]string{}
	for _, profile := range append(profiles, selected) {
		if !profile.DesktopSaved {
			continue
		}
		if profile.DesktopDirectory != "" && !sameDirectory(profile.DesktopDirectory, directory) {
			continue
		}
		source, err := desktopCodeDirectory(directory, profile)
		if err != nil {
			return err
		}
		entries, err := os.ReadDir(source)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if !(strings.HasPrefix(name, "local_") && strings.HasSuffix(name, ".json")) && !strings.HasPrefix(name, "deleted_") {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return errors.New("Desktop Code 会话文件包含链接")
			}
			if current := files[entry.Name()]; current == nil || info.ModTime().After(current.ModTime()) {
				files[entry.Name()], sources[entry.Name()] = info, filepath.Join(source, entry.Name())
			}
		}
	}
	for name, source := range sources {
		destination := filepath.Join(target, name)
		if strings.HasPrefix(name, "local_") {
			marker := files["deleted_"+strings.TrimSuffix(strings.TrimPrefix(name, "local_"), ".json")]
			if marker != nil && !marker.ModTime().Before(files[name].ModTime()) {
				if err := os.Remove(destination); err != nil && !os.IsNotExist(err) {
					return err
				}
				continue
			}
		}
		if strings.HasPrefix(name, "deleted_") {
			if session := files["local_"+strings.TrimPrefix(name, "deleted_")+".json"]; session != nil && session.ModTime().After(files[name].ModTime()) {
				if err := os.Remove(destination); err != nil && !os.IsNotExist(err) {
					return err
				}
				continue
			}
		}
		if sameDirectory(source, destination) {
			continue
		}
		data, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(name, "local_") {
			if err := providers.WriteBytes(destination, data); err != nil {
				return err
			}
			modified := files[name].ModTime()
			if err := os.Chtimes(destination, modified, modified); err != nil {
				return err
			}
			continue
		}
		var record struct {
			CLISessionID string `json:"cliSessionId"`
			RemoteTarget any    `json:"remoteTarget"`
			SSHConfig    any    `json:"sshConfig"`
			MovedToCloud any    `json:"movedToCloud"`
		}
		if err := json.Unmarshal(data, &record); err != nil {
			return err
		}
		if record.CLISessionID == "" || record.RemoteTarget != nil || record.SSHConfig != nil || record.MovedToCloud != nil {
			continue
		}
		if info, err := os.Lstat(destination); err == nil && !info.Mode().IsRegular() {
			return errors.New("Desktop Code 目标会话文件包含链接")
		} else if err != nil && !os.IsNotExist(err) {
			return err
		}
		if data, err = keepRemoteSessions(data, destination); err != nil {
			return err
		}
		if err := providers.WriteBytes(destination, data); err != nil {
			return err
		}
		modified := files[name].ModTime()
		if err := os.Chtimes(destination, modified, modified); err != nil {
			return err
		}
	}
	return nil
}

// keepRemoteSessions 去掉来源账号的远程会话编号并保留目标账号自己的编号
func keepRemoteSessions(data []byte, destination string) ([]byte, error) {
	var record map[string]json.RawMessage
	if err := json.Unmarshal(data, &record); err != nil {
		return nil, err
	}
	var source, target struct {
		IDs []string `json:"bridgeSessionIds"`
	}
	if err := json.Unmarshal(data, &source); err != nil {
		return nil, err
	}
	if previous, err := os.ReadFile(destination); err == nil {
		if err := json.Unmarshal(previous, &target); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	own := slices.DeleteFunc(target.IDs, func(id string) bool { return slices.Contains(source.IDs, id) })
	delete(record, "bridgeSessionIds")
	if len(own) > 0 {
		encoded, err := json.Marshal(own)
		if err != nil {
			return nil, err
		}
		record["bridgeSessionIds"] = encoded
	}
	return json.Marshal(record)
}

// syncDesktopTasks 将切出账号的计划任务带到目标账号，只删除切出账号曾有且已删掉的任务
func (store *Store) syncDesktopTasks(directory string, from, to ClaudeProfile) error {
	read := func(profile ClaudeProfile) (string, map[string]json.RawMessage, []json.RawMessage, error) {
		root, err := desktopCodeDirectory(directory, profile)
		if err != nil {
			return "", nil, nil, err
		}
		path := filepath.Join(root, "scheduled-tasks.json")
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			return path, nil, nil, nil
		}
		if err != nil {
			return "", nil, nil, err
		}
		var file map[string]json.RawMessage
		var tasks []json.RawMessage
		if err := json.Unmarshal(data, &file); err != nil {
			return "", nil, nil, fmt.Errorf("读取计划任务: %w", err)
		}
		if raw := file["scheduledTasks"]; raw != nil {
			if err := json.Unmarshal(raw, &tasks); err != nil {
				return "", nil, nil, fmt.Errorf("读取计划任务: %w", err)
			}
		}
		return path, file, tasks, nil
	}
	_, file, tasks, err := read(from)
	if err != nil || file == nil {
		return err
	}
	path, _, existing, err := read(to)
	if err != nil {
		return err
	}
	knownPath := filepath.Join(store.dataDir, "desktop-tasks.json")
	known := map[string]map[string]bool{}
	if data, err := os.ReadFile(knownPath); err == nil {
		if err := json.Unmarshal(data, &known); err != nil {
			return err
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	identity := func(task json.RawMessage) string {
		var value struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(task, &value)
		return value.ID
	}
	for _, profile := range []ClaudeProfile{from, to} {
		if known[profile.AccountUUID] == nil {
			known[profile.AccountUUID] = map[string]bool{}
		}
	}
	source, target := known[from.AccountUUID], known[to.AccountUUID]
	present := map[string]bool{}
	for _, task := range tasks {
		present[identity(task)] = true
	}
	for _, task := range existing {
		if id := identity(task); !present[id] && !source[id] {
			tasks = append(tasks, task)
			target[id] = true
		}
	}
	maps.Copy(source, present)
	maps.Copy(target, source)
	if tasks == nil {
		tasks = []json.RawMessage{}
	}
	if file["scheduledTasks"], err = json.Marshal(tasks); err != nil {
		return err
	}
	if err := providers.WriteJSON(path, file); err != nil {
		return err
	}
	return providers.WriteJSON(knownPath, known)
}
