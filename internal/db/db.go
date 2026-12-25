// Package db 是 SQLite 连接、schema 与迁移。
package db

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"

	_ "modernc.org/sqlite" // 纯 Go 驱动，FTS5 内置
)

// Open 打开库文件并按需迁移；目录由调用方保证存在。
func Open(path string) (*sql.DB, error) {
	// 先把库文件按 0600 建出来：交给驱动新建的话会走 umask（常见 0644），
	// 同机别的账号就能直接读走整份剪贴板历史。
	if path != "" && !strings.HasPrefix(path, ":memory:") {
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_ = f.Chmod(0o600)
			_ = f.Close()
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("打开数据库 %s: %w", path, err)
	}
	// 单连接：SQLite 写串行，也避免 :memory: 被拆成多个库
	db.SetMaxOpenConns(1)
	if err := tune(db); err != nil {
		db.Close()
		return nil, err
	}
	// WAL / SHM 是驱动自己建的（新建 mode 管不到），升级前留下的也可能是 0644：
	// 每次打开都收紧一次，三个文件而已，代价可以忽略。
	// 收紧失败不能吞：权限没收进去意味着同机别的账号能读走整份剪贴板历史。
	if err := tightenFiles(path); err != nil {
		db.Close()
		return nil, err
	}
	if err := Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := tightenFiles(path); err != nil { // Migrate 可能新建 WAL
		db.Close()
		return nil, err
	}
	return db, nil
}

// chmodFile 便于测试注入失败（默认 os.Chmod）。
var chmodFile = os.Chmod

// tightenFiles 把库文件及其 WAL/SHM 收紧到 0600（只处理真实文件路径）。
// 任一文件 chmod 失败就返回错误（不再静默吞掉）。
func tightenFiles(path string) error {
	if path == "" || strings.HasPrefix(path, ":memory:") {
		return nil
	}
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		if _, err := os.Stat(f); err == nil {
			if err := chmodFile(f, 0o600); err != nil {
				return fmt.Errorf("收紧库文件权限 %s: %w", f, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("检查库文件 %s: %w", f, err)
		}
	}
	return nil
}

// OpenMemory 是测试用的内存库（已迁移）。
func OpenMemory() (*sql.DB, error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := tune(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := Migrate(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// tune 设连接级 PRAGMA。
func tune(db *sql.DB) error {
	for _, pragma := range []string{
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 5000",
		"PRAGMA journal_mode = WAL",
	} {
		if _, err := db.Exec(pragma); err != nil {
			return fmt.Errorf("%s: %w", pragma, err)
		}
	}
	return nil
}
