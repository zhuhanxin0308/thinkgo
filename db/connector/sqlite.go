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
	path, created, err := prepareSqliteFile(validated.Database)
	if err != nil {
		return nil, err
	}
	dsn := buildSqliteDSN(validated, path)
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

func buildSqliteDSN(config db.Config, path string) string {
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
	if strings.Contains(path, "?") {
		// 工作目录可包含问号。驱动从问号后读取选项，SQLite 忽略片段，保持普通文件原有的打开方式。
		file := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
		path = file.String() + "#"
	}
	return path + "?" + query.Encode()
}

func prepareSqliteFile(configured string) (string, os.FileInfo, error) {
	if configured == ":memory:" {
		return configured, nil, nil
	}
	if strings.ContainsAny(configured, "?#") || strings.HasPrefix(strings.ToLower(configured), "file:") {
		return "", nil, fmt.Errorf("%w: SQLite database 必须是普通文件路径，不能包含 URI 参数", db.ErrInvalidDatabaseConfig)
	}
	// 以连接初始化时的工作目录为准，让文件创建、池内后续连接和失败清理使用同一绝对路径。
	if !filepath.IsAbs(configured) {
		absolute, err := filepath.Abs(configured)
		if err != nil {
			return "", nil, err
		}
		configured = absolute
	}
	path := filepath.Clean(configured)
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return "", nil, fmt.Errorf("%w: SQLite 路径必须是普通文件", db.ErrInvalidDatabaseConfig)
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(path, 0o600); err != nil {
				return "", nil, err
			}
		}
		return path, nil, nil
	}
	if !os.IsNotExist(err) {
		return "", nil, err
	}
	handle, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return "", nil, err
	}
	created, statErr := handle.Stat()
	if err := errors.Join(statErr, handle.Close()); err != nil {
		return "", nil, errors.Join(err, removeCreatedSqliteFile(path, created))
	}
	return path, created, nil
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
