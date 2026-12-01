package connector

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"

	_ "github.com/mattn/go-sqlite3"
)

// Sqlite 连接器会验证文件路径并启用外键、忙等待和 WAL。
type Sqlite struct{}

func (s *Sqlite) Connect(config db.Config) (db.Connection, error) {
	validated, err := validateConnectorConfig(config, "sqlite", false, true)
	if err != nil {
		return nil, err
	}
	settings, err := sqlitePoolConfig(validated)
	if err != nil {
		return nil, err
	}
	dsn, path, err := buildSqliteDSN(validated)
	if err != nil {
		return nil, err
	}
	created, err := prepareSqliteFile(path)
	if err != nil {
		return nil, err
	}
	connection, err := openSQLConnectionWithPool("sqlite3", dsn, &builder.Sqlite{}, settings)
	if err != nil && created != nil {
		return nil, errors.Join(err, removeCreatedSqliteFile(path, created))
	}
	return connection, err
}

func sqlitePoolConfig(config db.Config) (sqlConnectionPoolConfig, error) {
	if config.Database == ":memory:" {
		if config.MaxOpenConns > 1 || config.MaxIdleConns > 1 {
			return sqlConnectionPoolConfig{}, fmt.Errorf("%w: :memory: SQLite 只能使用一个池连接", db.ErrInvalidDatabaseConfig)
		}
		return sqlConnectionPoolConfig{
			MaxOpenConns:    1,
			MaxIdleConns:    1,
			ConnMaxLifetime: 0,
			ConnMaxIdleTime: 0,
		}, nil
	}
	return resolveSQLConnectionPoolConfig(config)
}

func buildSqliteDSN(config db.Config) (string, string, error) {
	if config.Database != ":memory:" && (strings.ContainsAny(config.Database, "?#") || strings.HasPrefix(strings.ToLower(config.Database), "file:")) {
		return "", "", fmt.Errorf("%w: SQLite database 必须是普通文件路径，不能包含 URI 参数", db.ErrInvalidDatabaseConfig)
	}
	path := filepath.Clean(config.Database)
	// 消去路径段后仍保留原来的文件语义，不能把普通文件变成内存库或 URI。
	if config.Database != ":memory:" && (path == ":memory:" || strings.HasPrefix(strings.ToLower(path), "file:")) {
		path = "." + string(filepath.Separator) + path
	}
	params := map[string]string{
		"_busy_timeout": "5000",
		"_foreign_keys": "on",
	}
	if config.Database != ":memory:" {
		params["_journal_mode"] = "WAL"
	}
	for key, value := range config.Params {
		params[key] = value
	}
	query := url.Values{}
	for key, value := range params {
		query.Set(key, value)
	}
	return path + "?" + query.Encode(), path, nil
}

func prepareSqliteFile(path string) (os.FileInfo, error) {
	if path == ":memory:" {
		return nil, nil
	}
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: SQLite 路径必须是普通文件", db.ErrInvalidDatabaseConfig)
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(path, 0o600); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	if !os.IsNotExist(err) {
		return nil, err
	}
	handle, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	created, statErr := handle.Stat()
	if err := errors.Join(statErr, handle.Close()); err != nil {
		return nil, errors.Join(err, removeCreatedSqliteFile(path, created))
	}
	return created, nil
}

// removeCreatedSqliteFile 仅清理本次预创建的文件，跳过已经删除或替换的目标。
func removeCreatedSqliteFile(path string, created os.FileInfo) error {
	current, err := os.Lstat(path)
	if os.IsNotExist(err) || err == nil && !os.SameFile(created, current) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.Remove(path)
}
