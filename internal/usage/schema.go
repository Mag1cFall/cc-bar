package usage

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
)

const (
	currentSchemaVersion = 2
	rollupBucketMs       = 15 * 60 * 1000
)

const schemaTables = `
CREATE TABLE IF NOT EXISTS usage_source (id INTEGER PRIMARY KEY, path TEXT NOT NULL UNIQUE);
CREATE TABLE IF NOT EXISTS usage_conv (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE);
CREATE TABLE IF NOT EXISTS usage_model (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE);
CREATE TABLE IF NOT EXISTS usage_speed (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE);
CREATE TABLE IF NOT EXISTS usage (
 id INTEGER PRIMARY KEY,
 key_hash BLOB NOT NULL,
 source_id INTEGER NOT NULL,
 app INTEGER NOT NULL,
 conv_id INTEGER NOT NULL,
 model_id INTEGER NOT NULL,
 speed_id INTEGER NOT NULL,
 time INTEGER NOT NULL,
 input INTEGER NOT NULL,
 output INTEGER NOT NULL,
 cache_read INTEGER NOT NULL,
 cache_write INTEGER NOT NULL,
 cost REAL,
 cache_write_1h INTEGER NOT NULL DEFAULT 0,
 dsh_key TEXT
);
CREATE TABLE IF NOT EXISTS usage_cost (
 usage_id INTEGER PRIMARY KEY,
 input REAL NOT NULL,
 output REAL NOT NULL,
 cache_read REAL NOT NULL,
 cache_write REAL NOT NULL
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS usage_rollup (
 bucket INTEGER NOT NULL,
 app INTEGER NOT NULL,
 model_id INTEGER NOT NULL,
 speed_id INTEGER NOT NULL,
 input INTEGER NOT NULL,
 output INTEGER NOT NULL,
 cache_read INTEGER NOT NULL,
 cache_write INTEGER NOT NULL,
 cache_write_1h INTEGER NOT NULL,
 requests INTEGER NOT NULL,
 cost REAL NOT NULL,
 PRIMARY KEY(bucket,app,model_id,speed_id)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS conv_summary (
 conv_id INTEGER PRIMARY KEY,
 app INTEGER NOT NULL,
 first_time INTEGER NOT NULL,
 last_time INTEGER NOT NULL,
 input INTEGER NOT NULL,
 output INTEGER NOT NULL,
 cache_read INTEGER NOT NULL,
 cache_write INTEGER NOT NULL,
 cache_write_1h INTEGER NOT NULL,
 requests INTEGER NOT NULL,
 cost REAL NOT NULL,
 models TEXT NOT NULL,
 fast_requests INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS scan_file (
 path TEXT PRIMARY KEY,length INTEGER NOT NULL,modified INTEGER NOT NULL,
 offset INTEGER NOT NULL,model TEXT,speed TEXT,signature TEXT,
 session TEXT,emitting TEXT,title TEXT,cwd TEXT,branch TEXT,
 subtasks INTEGER NOT NULL DEFAULT 0,sidechain_all INTEGER
);
CREATE TABLE IF NOT EXISTS conversation (
 id TEXT PRIMARY KEY,title TEXT,cwd TEXT,source TEXT,branch TEXT,
 subtasks INTEGER NOT NULL DEFAULT 0,project TEXT,project_status TEXT,
 cache_write_avail INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS scan_meta(name TEXT PRIMARY KEY,value INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS scan_blob(name TEXT PRIMARY KEY,value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS scan_candidate(
 path TEXT NOT NULL,session TEXT NOT NULL,cwd TEXT NOT NULL,
 sidechain INTEGER NOT NULL,PRIMARY KEY(path,session,cwd,sidechain)
);`

const schemaIndexesAndTriggers = `
CREATE UNIQUE INDEX IF NOT EXISTS usage_key_hash ON usage(key_hash);
CREATE INDEX IF NOT EXISTS usage_app_time ON usage(app,time);
CREATE INDEX IF NOT EXISTS usage_conv_time ON usage(conv_id,time);
CREATE INDEX IF NOT EXISTS usage_source_idx ON usage(source_id);
CREATE INDEX IF NOT EXISTS usage_missing_cost ON usage(app,speed_id,model_id) WHERE cost IS NULL AND app<>2;
CREATE INDEX IF NOT EXISTS conv_summary_time ON conv_summary(last_time,first_time);
CREATE TRIGGER IF NOT EXISTS usage_ai AFTER INSERT ON usage BEGIN
 INSERT INTO usage_rollup(bucket,app,model_id,speed_id,input,output,cache_read,cache_write,cache_write_1h,requests,cost)
 VALUES(NEW.time/900000,NEW.app,NEW.model_id,NEW.speed_id,NEW.input,NEW.output,NEW.cache_read,NEW.cache_write,NEW.cache_write_1h,1,COALESCE(NEW.cost,0))
 ON CONFLICT(bucket,app,model_id,speed_id) DO UPDATE SET
  input=input+excluded.input,
  output=output+excluded.output,
  cache_read=cache_read+excluded.cache_read,
  cache_write=cache_write+excluded.cache_write,
  cache_write_1h=cache_write_1h+excluded.cache_write_1h,
  requests=requests+1,
  cost=cost+excluded.cost;
END;
CREATE TRIGGER IF NOT EXISTS usage_ad AFTER DELETE ON usage BEGIN
 UPDATE usage_rollup SET
  input=input-OLD.input,
  output=output-OLD.output,
  cache_read=cache_read-OLD.cache_read,
  cache_write=cache_write-OLD.cache_write,
  cache_write_1h=cache_write_1h-OLD.cache_write_1h,
  requests=requests-1,
  cost=cost-COALESCE(OLD.cost,0)
 WHERE bucket=OLD.time/900000 AND app=OLD.app AND model_id=OLD.model_id AND speed_id=OLD.speed_id;
 DELETE FROM usage_rollup
 WHERE bucket=OLD.time/900000 AND app=OLD.app AND model_id=OLD.model_id AND speed_id=OLD.speed_id AND requests<=0;
 DELETE FROM usage_cost WHERE usage_id=OLD.id;
END;
CREATE TRIGGER IF NOT EXISTS usage_au AFTER UPDATE ON usage
WHEN OLD.time<>NEW.time OR OLD.app<>NEW.app OR OLD.model_id<>NEW.model_id OR OLD.speed_id<>NEW.speed_id
 OR OLD.input<>NEW.input OR OLD.output<>NEW.output OR OLD.cache_read<>NEW.cache_read OR OLD.cache_write<>NEW.cache_write
 OR OLD.cache_write_1h<>NEW.cache_write_1h OR OLD.cost IS NOT NEW.cost
BEGIN
 UPDATE usage_rollup SET
  input=input-OLD.input,
  output=output-OLD.output,
  cache_read=cache_read-OLD.cache_read,
  cache_write=cache_write-OLD.cache_write,
  cache_write_1h=cache_write_1h-OLD.cache_write_1h,
  requests=requests-1,
  cost=cost-COALESCE(OLD.cost,0)
 WHERE bucket=OLD.time/900000 AND app=OLD.app AND model_id=OLD.model_id AND speed_id=OLD.speed_id;
 DELETE FROM usage_rollup
 WHERE bucket=OLD.time/900000 AND app=OLD.app AND model_id=OLD.model_id AND speed_id=OLD.speed_id AND requests<=0;
 INSERT INTO usage_rollup(bucket,app,model_id,speed_id,input,output,cache_read,cache_write,cache_write_1h,requests,cost)
 VALUES(NEW.time/900000,NEW.app,NEW.model_id,NEW.speed_id,NEW.input,NEW.output,NEW.cache_read,NEW.cache_write,NEW.cache_write_1h,1,COALESCE(NEW.cost,0))
 ON CONFLICT(bucket,app,model_id,speed_id) DO UPDATE SET
  input=input+excluded.input,
  output=output+excluded.output,
  cache_read=cache_read+excluded.cache_read,
  cache_write=cache_write+excluded.cache_write,
  cache_write_1h=cache_write_1h+excluded.cache_write_1h,
  requests=requests+1,
  cost=cost+excluded.cost;
END;`

// hashEventKey 计算去重主键的128位确定性摘要
func hashEventKey(key string) [16]byte {
	sum := sha256.Sum256([]byte(key))
	var out [16]byte
	copy(out[:], sum[:16])
	return out
}

// checkSchema 在写入前拒绝旧格式数据库，只读检查不改动文件
func checkSchema(path string) error {
	if info, err := os.Stat(path); os.IsNotExist(err) || err == nil && info.Size() == 0 {
		return nil
	} else if err != nil {
		return err
	}
	options := url.Values{"mode": {"ro"}, "_pragma": {"busy_timeout(10000)"}}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?"+options.Encode())
	if err != nil {
		return err
	}
	defer db.Close()
	var version int
	if err := db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version < currentSchemaVersion {
		return errors.New("统计数据库来自 0.1.5 或更早版本，数据未改动。请先下载并运行一次 CCBar 0.1.8 完成转换，再打开此版本：\nhttps://github.com/Mag1cFall/cc-bar/releases/tag/v0.1.8")
	}
	return nil
}
