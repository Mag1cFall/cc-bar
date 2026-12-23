package usage

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/cc-bar/internal/model"
)

var sessionUUID = regexp.MustCompile(`[0-9a-fA-F]{8}(?:-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

type scanFile struct {
	app    model.UsageApp
	path   string
	parent string
	uuid   string
	info   fs.FileInfo
}

type fileStamp struct {
	length   int64
	modified int64
}

// fileTicks 沿用已有CSharp扫描游标的百纳秒时间格式
func fileTicks(info fs.FileInfo) int64 {
	return info.ModTime().UnixNano()/100 + 621355968000000000
}

// loadFileStamps 一次性读取scan_file全部游标以便内存中跳过未变更文件
func (store *Store) loadFileStamps(ctx context.Context) (map[string]fileStamp, error) {
	rows, err := store.db.QueryContext(ctx, "SELECT path,length,modified FROM scan_file")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stamps := map[string]fileStamp{}
	for rows.Next() {
		var path string
		var stamp fileStamp
		if err = rows.Scan(&path, &stamp.length, &stamp.modified); err != nil {
			return nil, err
		}
		stamps[path] = stamp
	}
	return stamps, rows.Err()
}

// Scan 增量扫描全部本地来源且仅在有实际变更时更新视图版本
func (store *Store) Scan(ctx context.Context, rebuild bool) (scanErr error) {
	store.gate.Lock()
	defer store.gate.Unlock()

	mutated := rebuild
	convsMutated := rebuild
	claudeMutated := false
	codexConvChanged := false
	claudeConvChanged := false
	announced := false
	beginScan := func() {
		if announced {
			return
		}
		announced = true
		store.statusMu.Lock()
		store.status.IsScanning = true
		store.status.Error = ""
		store.status.FilesCompleted = 0
		store.status.FilesTotal = 0
		store.statusMu.Unlock()
		store.notify(false)
	}
	addProgress := func(delta int) int {
		if delta <= 0 {
			return 0
		}
		store.statusMu.Lock()
		if !announced {
			announced = true
			store.status.IsScanning = true
			store.status.Error = ""
			store.status.FilesCompleted = 0
			store.status.FilesTotal = 0
		}
		base := store.status.FilesCompleted
		store.status.FilesTotal += delta
		store.statusMu.Unlock()
		store.notify(false)
		return base
	}
	setProgress := func(completed int, notify bool) {
		store.statusMu.Lock()
		if completed > store.status.FilesCompleted {
			store.status.FilesCompleted = completed
		}
		if store.status.FilesCompleted > store.status.FilesTotal {
			store.status.FilesTotal = store.status.FilesCompleted
		}
		store.statusMu.Unlock()
		if notify {
			store.notify(false)
		}
	}
	defer func() {
		now := time.Now()
		store.statusMu.Lock()
		store.status.IsScanning = false
		store.status.LastScanAt = &now
		if scanErr != nil {
			store.status.Error = scanErr.Error()
		} else {
			store.status.Error = ""
		}
		store.statusMu.Unlock()
		if mutated || announced || scanErr != nil {
			store.notify(mutated)
		}
		if mutated {
			_, _ = store.db.Exec("PRAGMA wal_checkpoint(PASSIVE)")
		}
	}()

	if rebuild {
		beginScan()
		if err := store.resetLocalData(ctx); err != nil {
			return err
		}
	}

	known, err := store.loadFileStamps(ctx)
	if err != nil {
		return err
	}

	dirty := []scanFile{}
	var problems []error
	roots := []scanFile{
		{app: model.UsageCodex, path: filepath.Join(store.home, ".codex", "sessions")},
		{app: model.UsageCodex, path: filepath.Join(store.home, ".codex", "archived_sessions")},
		{app: model.UsageClaude, path: filepath.Join(store.home, ".claude", "projects")},
	}
	for _, app := range []model.UsageApp{model.UsagePi, model.UsageOmp} {
		for _, path := range SessionRoots(store.home, app) {
			roots = append(roots, scanFile{app: app, path: path})
		}
	}
	seen := map[string]bool{}
	for _, root := range roots {
		err := filepath.WalkDir(root.path, func(path string, entry fs.DirEntry, walkErr error) error {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			if walkErr != nil {
				return walkErr
			}
			if !entry.IsDir() && strings.HasSuffix(strings.ToLower(entry.Name()), ".jsonl") {
				key := strings.ToLower(path)
				if !seen[key] {
					seen[key] = true
					info, infoErr := entry.Info()
					if infoErr != nil {
						return nil
					}
					if stamp, ok := known[path]; ok && stamp.length == info.Size() && stamp.modified == fileTicks(info) {
						return ctx.Err()
					}
					dirty = append(dirty, scanFile{app: root.app, path: path, info: info})
				}
			}
			return ctx.Err()
		})
		if err != nil {
			problems = append(problems, err)
		}
	}

	if len(dirty) > 0 {
		ompHeaders := map[string]string{}
		var ompRoots []string
		for index := range dirty {
			dirty[index].uuid = strings.ToLower(sessionUUID.FindString(strings.TrimSuffix(filepath.Base(dirty[index].path), ".jsonl")))
			if dirty[index].app == model.UsageOmp {
				if ompRoots == nil {
					ompRoots = SessionRoots(store.home, model.UsageOmp)
				}
				dirty[index].parent = ompParent(dirty[index].path, ompRoots, ompHeaders)
			}
		}
		sort.Slice(dirty, func(i, j int) bool {
			if dirty[i].app != dirty[j].app {
				return dirty[i].app < dirty[j].app
			}
			if (dirty[i].parent == "") != (dirty[j].parent == "") {
				return dirty[i].parent == ""
			}
			if dirty[i].uuid != dirty[j].uuid {
				return dirty[i].uuid < dirty[j].uuid
			}
			return dirty[i].path < dirty[j].path
		})
		baseCompleted := addProgress(len(dirty))
		result, err := store.scanLogs(ctx, dirty, func(completed int) { setProgress(baseCompleted+completed, true) })
		mutated = mutated || len(result.changed) > 0
		convsMutated = convsMutated || len(result.changed) > 0
		claudeMutated = result.changed[model.UsageClaude]
		codexConvChanged = result.conversations[model.UsageCodex]
		claudeConvChanged = result.conversations[model.UsageClaude]
		problems = append(problems, result.problems...)
		if err != nil {
			return errors.Join(append(problems, err)...)
		}
	}

	if changed, err := store.scanOpenCode(ctx, rebuild); err != nil {
		problems = append(problems, err)
	} else if changed {
		mutated = true
		convsMutated = true
	}
	if changed, err := store.scanDsh(ctx, known, rebuild); err != nil {
		problems = append(problems, err)
	} else if changed {
		mutated = true
		convsMutated = true
	}
	agChanged, agErr := store.scanAntigravity(ctx, known, rebuild, addProgress, setProgress)
	if agErr != nil {
		problems = append(problems, agErr)
	}
	if agChanged {
		mutated = true
		convsMutated = true
	}
	if changed, err := store.mergeImported(ctx, known, rebuild || claudeMutated); err != nil {
		problems = append(problems, err)
	} else if changed {
		mutated = true
	}
	titlesChanged, titleErr := store.applyTitles(ctx, known, rebuild, codexConvChanged, claudeConvChanged)
	if titleErr != nil {
		problems = append(problems, titleErr)
	} else if titlesChanged {
		mutated = true
	}
	if rebuild || convsMutated || titlesChanged {
		if changed, err := store.resolveProjects(ctx); err != nil {
			problems = append(problems, err)
		} else if changed {
			mutated = true
		}
	}
	if rebuild {
		if _, err := store.repriceAll(ctx); err != nil {
			problems = append(problems, err)
		}
	}
	return errors.Join(problems...)
}

// resetLocalData 清空可从现存日志重新得到的数据，保留 Cursor 记录与来源已删除的历史
//
// OpenCode 的全部会话共用一个数据库文件，文件存在不代表会话仍在，其记录由重扫原位更新
func (store *Store) resetLocalData(ctx context.Context) error {
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "CREATE TEMP TABLE present_path(path TEXT PRIMARY KEY) WITHOUT ROWID"); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT path FROM usage_source UNION SELECT path FROM scan_file UNION SELECT path FROM scan_candidate")
	if err != nil {
		return err
	}
	var present []string
	for rows.Next() {
		var path string
		if err = rows.Scan(&path); err != nil {
			rows.Close()
			return err
		}
		file := path
		if path == "imported-backfill" {
			file = store.importedPath()
		}
		// 无法确认已删除的来源按保留处理，避免磁盘暂时不可用时丢失历史
		if _, statErr := os.Stat(file); statErr == nil {
			present = append(present, path)
		}
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return err
	}
	insert, err := tx.PrepareContext(ctx, "INSERT INTO present_path(path) VALUES(?)")
	if err != nil {
		return err
	}
	defer insert.Close()
	for _, path := range present {
		if _, err = insert.ExecContext(ctx, path); err != nil {
			return err
		}
	}
	stmts := []string{
		"DROP TRIGGER IF EXISTS usage_ad",
		"CREATE TEMP TABLE reset_conv AS SELECT DISTINCT conv_id FROM usage WHERE app NOT IN (2,4) AND source_id IN (SELECT id FROM usage_source WHERE path IN (SELECT path FROM present_path))",
		"DELETE FROM usage WHERE app NOT IN (2,4) AND source_id IN (SELECT id FROM usage_source WHERE path IN (SELECT path FROM present_path))",
		"DELETE FROM usage_cost WHERE usage_id NOT IN (SELECT id FROM usage)",
		"DELETE FROM usage_rollup WHERE app<>2",
		`INSERT INTO usage_rollup(bucket,app,model_id,speed_id,input,output,cache_read,cache_write,cache_write_1h,requests,cost)
 SELECT time/900000,app,model_id,speed_id,SUM(input),SUM(output),SUM(cache_read),SUM(cache_write),SUM(cache_write_1h),COUNT(*),COALESCE(SUM(cost),0)
 FROM usage WHERE app<>2 GROUP BY time/900000,app,model_id,speed_id`,
		"DELETE FROM scan_file WHERE path IN (SELECT path FROM present_path)",
		"DELETE FROM scan_candidate WHERE path IN (SELECT path FROM present_path)",
		"DELETE FROM scan_meta WHERE name NOT LIKE 'cursor:%' AND name NOT LIKE 'cursor-coverage:%'",
		"DELETE FROM scan_blob",
		"DELETE FROM conversation WHERE id NOT IN (SELECT name FROM usage_conv WHERE id IN (SELECT conv_id FROM usage))",
		schemaIndexesAndTriggers,
	}
	for _, stmt := range stmts {
		if _, err = tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	touched := map[int64]struct{}{}
	convs, err := tx.QueryContext(ctx, "SELECT conv_id FROM reset_conv")
	if err != nil {
		return err
	}
	for convs.Next() {
		var id int64
		if err = convs.Scan(&id); err != nil {
			convs.Close()
			return err
		}
		touched[id] = struct{}{}
	}
	if err = errors.Join(convs.Err(), convs.Close()); err != nil {
		return err
	}
	if err = refreshConvSummaries(ctx, tx, touched); err != nil {
		return err
	}
	for _, table := range []string{"present_path", "reset_conv"} {
		if _, err = tx.ExecContext(ctx, "DROP TABLE temp."+table); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return store.loadDicts()
}

// loadState 读取增量解析所需的模型身份标题和累计签名
func (store *Store) loadState(ctx context.Context, path string) (scanState, error) {
	state := scanState{Length: -1, Model: "unknown", Speed: "standard", Titles: map[string]string{}, Candidates: map[string][]projectCandidate{}}
	state.Session = sessionUUID.FindString(strings.TrimSuffix(filepath.Base(path), ".jsonl"))
	state.Emitting = state.Session
	var modelName, speed, signature, session, emitting, title, cwd, branch sql.NullString
	err := store.db.QueryRowContext(ctx, `SELECT length,modified,offset,model,speed,signature,session,emitting,title,cwd,branch,subtasks,sidechain_all FROM scan_file WHERE path=?`, path).Scan(&state.Length, &state.Modified, &state.Offset, &modelName, &speed, &signature, &session, &emitting, &title, &cwd, &branch, &state.Subtasks, &state.AllChain)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	state.Model = coalesce(modelName.String, state.Model)
	state.Speed = coalesce(speed.String, state.Speed)
	state.Signature = signature.String
	state.Session = coalesce(session.String, state.Session)
	state.Emitting = coalesce(emitting.String, state.Emitting)
	state.Title = title.String
	state.Cwd = cwd.String
	state.Branch = branch.String
	if state.Session != "" && state.Title != "" {
		state.Titles[state.Session] = state.Title
	}
	return state, nil
}

// saveStateStamp 使用指定文件签名与用量写入共同提交扫描游标
func saveStateStamp(ctx context.Context, tx *sql.Tx, path string, state scanState, stamp fileStamp) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO scan_file(path,length,modified,offset,model,speed,signature,session,emitting,title,cwd,branch,subtasks,sidechain_all)
 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(path) DO UPDATE SET length=excluded.length,modified=excluded.modified,
 offset=excluded.offset,model=excluded.model,speed=excluded.speed,signature=excluded.signature,session=excluded.session,
 emitting=excluded.emitting,title=excluded.title,cwd=excluded.cwd,branch=excluded.branch,subtasks=excluded.subtasks,sidechain_all=excluded.sidechain_all`, path, stamp.length, stamp.modified, state.Offset, state.Model, state.Speed, nullable(state.Signature), nullable(state.Session), nullable(state.Emitting), nullable(state.Title), nullable(state.Cwd), nullable(state.Branch), state.Subtasks, state.AllChain)
	return err
}

// saveState 与用量写入共同提交当前日志解析位置
func saveState(ctx context.Context, tx *sql.Tx, path string, state scanState, info fs.FileInfo) error {
	return saveStateStamp(ctx, tx, path, state, fileStamp{length: info.Size(), modified: fileTicks(info)})
}

const (
	scanBatchFiles = 256
	scanBatchRows  = 20000
)

// parsedLog 是单个日志文件新增部分的解析结果
type parsedLog struct {
	file  scanFile
	state scanState
	rows  []model.UsageRow
	reset bool
	same  bool
	err   error
}

// scanLogsResult 按来源汇总已提交的变更
type scanLogsResult struct {
	changed, conversations map[model.UsageApp]bool
	problems               []error
}

// inOrder 并行处理各项并按原顺序产出结果，停止迭代时取消并等待未完成的工作
func inOrder[T, R any](ctx context.Context, items []T, work func(context.Context, T) R) iter.Seq[R] {
	return func(yield func(R) bool) {
		ctx, cancel := context.WithCancel(ctx)
		var workers sync.WaitGroup
		defer workers.Wait()
		defer cancel()
		queue := make(chan chan R, min(8, max(1, runtime.NumCPU()/2)))
		workers.Go(func() {
			defer close(queue)
			for _, item := range items {
				slot := make(chan R, 1)
				select {
				case queue <- slot:
				case <-ctx.Done():
					return
				}
				workers.Go(func() { slot <- work(ctx, item) })
			}
		})
		for slot := range queue {
			if !yield(<-slot) {
				return
			}
		}
	}
}

// scanLogs 并行解析日志并按文件顺序分批写入
//
// 去重由先写入的文件决定归属，写入顺序须与 files 一致
func (store *Store) scanLogs(ctx context.Context, files []scanFile, progress func(int)) (scanLogsResult, error) {
	result := scanLogsResult{changed: map[model.UsageApp]bool{}, conversations: map[model.UsageApp]bool{}}
	var batch *writeBatch
	changed, conversations := map[model.UsageApp]bool{}, map[model.UsageApp]bool{}
	pendingFiles, pendingRows, completed := 0, 0, 0
	defer func() {
		if batch != nil {
			batch.rollback()
		}
	}()
	flush := func() error {
		if batch != nil {
			err := batch.commit(ctx)
			batch = nil
			if err != nil {
				return err
			}
			maps.Copy(result.changed, changed)
			maps.Copy(result.conversations, conversations)
		}
		pendingFiles, pendingRows = 0, 0
		progress(completed)
		return nil
	}
	for log := range inOrder(ctx, files, store.parseLog) {
		completed++
		if log.err != nil {
			if ctx.Err() != nil {
				break
			}
			result.problems = append(result.problems, fmt.Errorf("%s: %w", log.file.path, log.err))
			continue
		}
		if log.same {
			continue
		}
		if batch == nil {
			var err error
			if batch, err = store.beginWrite(ctx); err != nil {
				return result, err
			}
		}
		logChanged, conversationChanged, err := batch.saveLog(ctx, log)
		if err != nil {
			return result, fmt.Errorf("%s: %w", log.file.path, err)
		}
		if logChanged {
			changed[log.file.app] = true
		}
		if conversationChanged {
			conversations[log.file.app] = true
		}
		pendingFiles, pendingRows = pendingFiles+1, pendingRows+len(log.rows)
		if pendingFiles >= scanBatchFiles || pendingRows >= scanBatchRows {
			if err := flush(); err != nil {
				return result, err
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	return result, flush()
}

// parseLog 从上次游标起解析单个日志文件的完整行
func (store *Store) parseLog(ctx context.Context, file scanFile) (log parsedLog) {
	log.file = file
	state, err := store.loadState(ctx, file.path)
	if err != nil {
		log.err = err
		return log
	}
	info := file.info
	if state.Length == info.Size() && state.Modified == fileTicks(info) {
		log.same = true
		return log
	}
	if file.app == model.UsageClaude {
		state.IsSubagentPath = strings.Contains(strings.ReplaceAll(file.path, "\\", "/"), "/subagents/")
	}
	if file.app == model.UsageOmp {
		_, title, _ := harnessHeader(file.path)
		state.Title = coalesce(title, state.Title)
	}
	input, err := os.Open(file.path)
	if err != nil {
		log.err = err
		return log
	}
	defer input.Close()
	if state.Offset > info.Size() || state.Length == info.Size() {
		log.reset = true
		isSub := state.IsSubagentPath
		state = scanState{Length: -1, Model: "unknown", Speed: "standard", IsSubagentPath: isSub, Titles: map[string]string{}, Candidates: map[string][]projectCandidate{}, Session: sessionUUID.FindString(strings.TrimSuffix(filepath.Base(file.path), ".jsonl"))}
		state.Emitting = state.Session
	}
	if _, err = input.Seek(state.Offset, io.SeekStart); err != nil {
		log.err = err
		return log
	}
	reader := bufio.NewReaderSize(input, 131072)
	var long []byte
	for {
		if log.err = ctx.Err(); log.err != nil {
			return log
		}
		line, readErr := reader.ReadSlice('\n')
		if readErr == bufio.ErrBufferFull {
			long = append(long[:0], line...)
			for readErr == bufio.ErrBufferFull {
				line, readErr = reader.ReadSlice('\n')
				long = append(long, line...)
			}
			line = long
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			log.err = readErr
			return log
		}
		if state.Offset+int64(len(line)) > info.Size() {
			break
		}
		var row *model.UsageRow
		switch file.app {
		case model.UsageCodex:
			row = store.parseCodexLine(line, file.path, state.Offset, &state)
		case model.UsageClaude:
			row = store.parseClaudeLine(line, &state)
		case model.UsagePi, model.UsageOmp:
			row = store.parseHarnessLine(line, &state, file.app)
		}
		if row != nil {
			if file.parent != "" {
				row.Conversation = "omp:" + file.parent
			}
			log.rows = append(log.rows, *row)
		}
		state.Offset += int64(len(line))
	}
	log.state = state
	return log
}

// saveLog 写入单个日志文件的用量、游标与会话信息，返回用量或元数据变更及会话变更
func (batch *writeBatch) saveLog(ctx context.Context, log parsedLog) (bool, bool, error) {
	file, state := log.file, log.state
	previous := batch.mutated
	batch.mutated = false
	defer func() { batch.mutated = batch.mutated || previous }()
	if log.reset {
		if err := batch.deleteBySource(ctx, file.path); err != nil {
			return false, false, err
		}
		if _, err := batch.tx.ExecContext(ctx, "DELETE FROM scan_candidate WHERE path=?", file.path); err != nil {
			return false, false, err
		}
	}
	for _, row := range log.rows {
		if err := batch.saveUsage(ctx, row, file.path); err != nil {
			return false, false, err
		}
	}
	if err := saveState(ctx, batch.tx, file.path, state, file.info); err != nil {
		return false, false, err
	}
	metaChanged := false
	convUpdated := false
	if file.app == model.UsageClaude {
		for session, candidates := range state.Candidates {
			sidechain := false
			for _, candidate := range candidates {
				sidechain = sidechain || candidate.Sidechain
				res, execErr := batch.tx.ExecContext(ctx, "INSERT OR IGNORE INTO scan_candidate(path,session,cwd,sidechain) VALUES(?,?,?,?)", file.path, session, candidate.Path, candidate.Sidechain)
				if execErr != nil {
					return false, false, execErr
				}
				if n, _ := res.RowsAffected(); n > 0 {
					metaChanged = true
				}
			}
			convChanged, convErr := saveConversation(ctx, batch.tx, "claude:"+session, state.Titles[session], state.Cwd, file.path, state.Branch, state.Subtasks || sidechain, true)
			if convErr != nil {
				return false, false, convErr
			}
			metaChanged = metaChanged || convChanged
			convUpdated = convUpdated || convChanged
		}
	} else if state.Session != "" {
		prefix := "codex:"
		if file.app == model.UsagePi {
			prefix = "pi:"
		}
		if file.app == model.UsageOmp {
			prefix = "omp:"
		}
		conversation, title := prefix+state.Session, state.Title
		cwd, source := state.Cwd, file.path
		if file.parent != "" {
			conversation = "omp:" + file.parent
			title = ""
			cwd, source = "", ""
			state.Subtasks = true
		}
		convChanged, convErr := saveConversation(ctx, batch.tx, conversation, title, cwd, source, state.Branch, state.Subtasks, file.app == model.UsagePi || file.app == model.UsageOmp || state.CacheSeen)
		if convErr != nil {
			return false, false, convErr
		}
		metaChanged = metaChanged || convChanged
		convUpdated = convUpdated || convChanged
	}
	return batch.mutated || metaChanged, convUpdated, nil
}

// repriceMissing 借助部分索引仅筛查当前价格目录可定价的缺失记录
func (store *Store) repriceMissing(ctx context.Context) (bool, error) {
	rows, err := store.db.QueryContext(ctx, "SELECT DISTINCT app,speed_id,model_id FROM usage WHERE cost IS NULL AND app<>2")
	if err != nil {
		return false, err
	}
	type combo struct {
		app     model.UsageApp
		speedID int64
		modelID int64
		speed   string
		model   string
	}
	rawCombos := []combo{}
	for rows.Next() {
		var c combo
		if err = rows.Scan(&c.app, &c.speedID, &c.modelID); err != nil {
			rows.Close()
			return false, err
		}
		rawCombos = append(rawCombos, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(rawCombos) == 0 {
		return false, err
	}
	modelNames, speedNames := store.dictSnapshot()
	eligible := []combo{}
	now := time.Now()
	for _, c := range rawCombos {
		c.model, c.speed = store.resolveDict(ctx, store.db, c.modelID, c.speedID, modelNames, speedNames)
		if store.pricing.canPrice(c.app, c.model, c.speed, now) {
			eligible = append(eligible, c)
		}
	}
	if len(eligible) == 0 {
		return false, nil
	}

	var updates []costUpdate
	for _, c := range eligible {
		qRows, qErr := store.db.QueryContext(ctx, `SELECT id,conv_id,time,input,output,cache_read,cache_write,cache_write_1h
 FROM usage WHERE cost IS NULL AND app<>2 AND app=? AND speed_id=? AND model_id=?`, c.app, c.speedID, c.modelID)
		if qErr != nil {
			return false, qErr
		}
		for qRows.Next() {
			var id, convID, ms int64
			row := model.UsageRow{App: c.app, Model: c.model, Speed: c.speed}
			if err = qRows.Scan(&id, &convID, &ms, &row.Input, &row.Output, &row.CacheRead, &row.CacheWrite, &row.CacheWrite1h); err != nil {
				qRows.Close()
				return false, err
			}
			row.Time = time.UnixMilli(ms)
			if cost := store.pricing.Cost(row); cost != nil {
				updates = append(updates, newCostUpdate(id, convID, row, *cost))
			}
		}
		err = qRows.Err()
		qRows.Close()
		if err != nil {
			return false, err
		}
	}
	return store.applyCostUpdates(ctx, updates)
}

// repriceAll 重算非上报费用记录并仅更新价格发生变化的条目
//
// OpenCode 记录不区分上报与估算费用，由扫描定价
func (store *Store) repriceAll(ctx context.Context) (bool, error) {
	rows, err := store.db.QueryContext(ctx, `SELECT u.id,u.app,u.conv_id,m.name,s.name,u.time,u.input,u.output,u.cache_read,u.cache_write,u.cache_write_1h,u.cost
 FROM usage u
 JOIN usage_model m ON m.id=u.model_id
 JOIN usage_speed s ON s.id=u.speed_id
 JOIN usage_source src ON src.id=u.source_id
 WHERE u.app NOT IN (2,4) AND s.name<>'unknown' AND src.path<>'imported-backfill'
  AND NOT EXISTS (SELECT 1 FROM usage_cost uc WHERE uc.usage_id=u.id)`)
	if err != nil {
		return false, err
	}
	var updates []costUpdate
	for rows.Next() {
		var id, convID, ms int64
		var row model.UsageRow
		var oldCost sql.NullFloat64
		if err = rows.Scan(&id, &row.App, &convID, &row.Model, &row.Speed, &ms, &row.Input, &row.Output, &row.CacheRead, &row.CacheWrite, &row.CacheWrite1h, &oldCost); err != nil {
			rows.Close()
			return false, err
		}
		row.Time = time.UnixMilli(ms)
		cost := store.pricing.Cost(row)
		if cost == nil {
			continue
		}
		if !oldCost.Valid || math.Abs(*cost-oldCost.Float64) > 1e-9 {
			updates = append(updates, newCostUpdate(id, convID, row, *cost))
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	return store.applyCostUpdates(ctx, updates)
}

type costUpdate struct {
	id, convID int64
	cost       float64
	speed      string
}

func newCostUpdate(id, convID int64, row model.UsageRow, cost float64) costUpdate {
	if row.App == model.UsageOpencode {
		_, _, row.Speed = billingModel(row.App, row.Model, row.Speed)
	}
	return costUpdate{id: id, convID: convID, cost: cost, speed: row.Speed}
}

// applyCostUpdates 同步写入估算费用和计价档位并更新会话汇总
func (store *Store) applyCostUpdates(ctx context.Context, updates []costUpdate) (bool, error) {
	if len(updates) == 0 {
		return false, nil
	}
	batch, err := store.beginWrite(ctx)
	if err != nil {
		return false, err
	}
	defer batch.rollback()
	stmt, err := batch.tx.PrepareContext(ctx, "UPDATE usage SET cost=?,speed_id=? WHERE id=?")
	if err != nil {
		return false, err
	}
	defer stmt.Close()
	for _, u := range updates {
		speedID, err := batch.internSpeed(ctx, u.speed)
		if err != nil {
			return false, err
		}
		if _, err = stmt.ExecContext(ctx, u.cost, speedID, u.id); err != nil {
			return false, err
		}
		batch.touchedConvs[u.convID] = struct{}{}
	}
	return true, batch.commit(ctx)
}

// modelLabel 保留OpenCode的提供商与模型组合
func modelLabel(root node) string {
	provider, name := str(root, "providerID"), str(root, "modelID")
	if provider != "" && name != "" {
		return provider + "/" + name
	}
	return ""
}

// sqliteFileSignature 组合文件大小修改时间与SQLite页头变更计数以零开销精准判重
func sqliteFileSignature(path string, info fs.FileInfo) (int64, int64) {
	sigSize := info.Size()
	sigMod := fileTicks(info)
	if f, err := os.Open(path); err == nil {
		var hdr [32]byte
		if n, _ := f.ReadAt(hdr[:], 0); n >= 28 {
			changeCounter := int64(binary.BigEndian.Uint32(hdr[24:28]))
			sigSize ^= changeCounter << 20
		}
		f.Close()
	}
	if walInfo, walErr := os.Stat(path + "-wal"); walErr == nil {
		sigSize ^= walInfo.Size() << 1
		if walTicks := fileTicks(walInfo); walTicks > sigMod {
			sigMod = walTicks
		}
	}
	return sigSize, sigMod
}

// scanOpenCode 只读扫描OpenCode数据库并先比对主库与WAL文件状态以跳过空扫描
func (store *Store) scanOpenCode(ctx context.Context, rebuild bool) (bool, error) {
	source := filepath.Join(store.home, ".local", "share", "opencode", "opencode.db")
	dbInfo, err := os.Stat(source)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	walInfo, walErr := os.Stat(source + "-wal")
	hasActiveWAL := walErr == nil && walInfo.Size() > 0
	sigSize, sigMod := sqliteFileSignature(source, dbInfo)
	if !rebuild && !hasActiveWAL {
		var savedSize, savedMod int64
		err1 := store.db.QueryRowContext(ctx, "SELECT value FROM scan_meta WHERE name='opencode-sig-size'").Scan(&savedSize)
		err2 := store.db.QueryRowContext(ctx, "SELECT value FROM scan_meta WHERE name='opencode-sig-mod'").Scan(&savedMod)
		if err1 == nil && err2 == nil && savedSize == sigSize && savedMod == sigMod {
			return false, nil
		}
	}

	read, err := sql.Open("sqlite", "file:"+filepath.ToSlash(source)+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return false, err
	}
	defer read.Close()
	read.SetMaxOpenConns(1)
	var last int64
	err = store.db.QueryRowContext(ctx, "SELECT value FROM scan_meta WHERE name='opencode'").Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	lastUpdated := last
	err = store.db.QueryRowContext(ctx, "SELECT value FROM scan_meta WHERE name='opencode-updated'").Scan(&lastUpdated)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	query := `SELECT m.id,m.session_id,m.time_created,m.time_updated,m.data,s.title,s.directory,w.branch
 FROM message m JOIN session s ON s.id=m.session_id LEFT JOIN workspace w ON w.id=s.workspace_id
 WHERE m.time_created>=? OR m.time_updated>=? ORDER BY m.time_created,m.id`
	rows, err := read.QueryContext(ctx, query, last, lastUpdated)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	type item struct {
		id, session, data, title, directory, branch string
		created, updated                            int64
	}
	batch, err := store.beginWrite(ctx)
	if err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			batch.rollback()
		}
	}()
	lastModel := map[string]string{}
	metadata := map[string]item{}
	for rows.Next() {
		var entry item
		var title, directory, branch sql.NullString
		if err = rows.Scan(&entry.id, &entry.session, &entry.created, &entry.updated, &entry.data, &title, &directory, &branch); err != nil {
			return false, err
		}
		entry.title, entry.directory, entry.branch = title.String, directory.String, branch.String
		last = max(last, entry.created)
		lastUpdated = max(lastUpdated, entry.updated)
		root, parseErr := parse([]byte(entry.data))
		if parseErr != nil {
			continue
		}
		if str(root, "role") == "user" {
			if inherited := modelLabel(obj(root, "model")); inherited != "" {
				lastModel[entry.session] = inherited
			}
			continue
		}
		if str(root, "role") != "assistant" {
			continue
		}
		tokens := obj(root, "tokens")
		if tokens == nil {
			continue
		}
		cache := obj(tokens, "cache")
		row := model.UsageRow{ID: "opencode:" + entry.id, App: model.UsageOpencode, Conversation: "opencode:" + entry.session, Model: coalesce(modelLabel(root), lastModel[entry.session], "unknown/unknown"), Speed: "standard", Time: time.UnixMilli(entry.created), Input: nonnegative(tokens, "input"), Output: nonnegative(tokens, "output") + nonnegative(tokens, "reasoning"), CacheRead: nonnegative(cache, "read"), CacheWrite: nonnegative(cache, "write"), Requests: 1}
		_, _, row.Speed = billingModel(row.App, row.Model, row.Speed)
		cost := number(root, "cost")
		if row.Totals().Tokens == 0 && integer(tokens, "total") == 0 && cost <= 0 {
			continue
		}
		if cost > 0 {
			row.Cost = &cost
		} else {
			row.Cost = store.pricing.Cost(row)
		}
		if err = batch.saveUsage(ctx, row, source); err != nil {
			return false, err
		}
		if _, exists := metadata[entry.session]; !exists {
			entry.data = ""
			metadata[entry.session] = entry
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	metaChanged := false
	for _, entry := range metadata {
		if strings.TrimSpace(entry.title) == "" {
			var text string
			if read.QueryRowContext(ctx, "SELECT data FROM part WHERE session_id=? AND json_extract(data,'$.type')='text' ORDER BY time_created,id LIMIT 1", entry.session).Scan(&text) == nil {
				if part, parseErr := parse([]byte(text)); parseErr == nil {
					entry.title = cleanTitle(str(part, "text"))
				}
			}
		}
		convChanged, convErr := saveConversation(ctx, batch.tx, "opencode:"+entry.session, entry.title, entry.directory, source, entry.branch, false, true)
		if convErr != nil {
			return false, convErr
		}
		metaChanged = metaChanged || convChanged
	}
	for name, val := range map[string]int64{
		"opencode":          last,
		"opencode-updated":  lastUpdated,
		"opencode-sig-size": sigSize,
		"opencode-sig-mod":  sigMod,
	} {
		if _, err = batch.tx.ExecContext(ctx, "INSERT INTO scan_meta(name,value) VALUES(?,?) ON CONFLICT(name) DO UPDATE SET value=excluded.value", name, val); err != nil {
			return false, err
		}
	}
	if err = batch.commit(ctx); err != nil {
		return false, err
	}
	committed = true
	return batch.mutated || metaChanged, nil
}

func (store *Store) importedPath() string {
	return filepath.Join(store.dataDir, "imported-usage-claude-2026H1-gapfill.json")
}

// mergeImported 只在缺少本地Claude日志的日期补入历史统计
func (store *Store) mergeImported(ctx context.Context, known map[string]fileStamp, rebuild bool) (bool, error) {
	path := store.importedPath()
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !rebuild {
		if stamp, ok := known[path]; ok && stamp.length == info.Size() && stamp.modified == fileTicks(info) {
			return false, nil
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	var entries []node
	decoder := jsonDecoder(data)
	if err = decoder.Decode(&entries); err != nil {
		return false, err
	}
	rows, err := store.db.QueryContext(ctx, `SELECT DISTINCT strftime('%Y-%m-%d',u.time/1000,'unixepoch','localtime')
 FROM usage u JOIN usage_source s ON s.id=u.source_id
 WHERE u.app=1 AND s.path<>'imported-backfill'`)
	if err != nil {
		return false, err
	}
	covered := map[string]bool{}
	for rows.Next() {
		var day string
		if err = rows.Scan(&day); err != nil {
			rows.Close()
			return false, err
		}
		covered[day] = true
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, err
	}
	batch, err := store.beginWrite(ctx)
	if err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			batch.rollback()
		}
	}()
	if err = batch.deleteBySource(ctx, "imported-backfill"); err != nil {
		return false, err
	}
	reference := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, entry := range entries {
		if str(entry, "app") != "claude" || !has(entry, "day") {
			continue
		}
		at := reference.Add(time.Duration(number(entry, "day") * float64(time.Second)))
		date := at.In(time.Local).Format("2006-01-02")
		if covered[date] {
			continue
		}
		name := coalesce(str(entry, "model"), "unknown")
		cost := number(entry, "costUSD")
		requests := max(integer(entry, "requestCount"), 1)
		for index := int64(0); index < requests; index++ {
			row := model.UsageRow{ID: fmt.Sprintf("imported:%s:%s:%d", name, date, index), App: model.UsageClaude, Conversation: "imported:cc-switch:" + name, Model: name, Speed: coalesce(str(entry, "speed"), "unknown"), Time: at, Requests: 1}
			if index == 0 {
				row.Input = integer(entry, "inputTokens")
				row.Output = integer(entry, "outputTokens")
				row.CacheRead = integer(entry, "cacheReadTokens")
				row.CacheWrite = integer(entry, "cacheCreationTokens")
				if has(entry, "costUSD") {
					row.Cost = &cost
				}
			} else {
				zero := 0.0
				row.Cost = &zero
			}
			if err = batch.saveUsage(ctx, row, "imported-backfill"); err != nil {
				return false, err
			}
		}
	}
	if err = saveState(ctx, batch.tx, path, scanState{Model: "imported", Speed: "standard", Offset: info.Size()}, info); err != nil {
		return false, err
	}
	if err = batch.commit(ctx); err != nil {
		return false, err
	}
	committed = true
	return batch.mutated, nil
}
