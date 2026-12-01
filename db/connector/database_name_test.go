package connector

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lib/pq"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestPostgresDriverPreservesDatabaseName(t *testing.T) {
	for _, name := range []string{"orders", "team blue", "team/blue", "/team", "/", "//team"} {
		config, err := pq.NewConfig(buildPgsqlDSN(db.Config{Hostname: "::1", Database: name}))
		if err != nil {
			t.Fatal(err)
		}
		if config.Database != name {
			t.Errorf("数据库名 %q 被 PostgreSQL 驱动读为 %q", name, config.Database)
		}
	}
}

func TestSQLiteFailureCleanupSkipsReplacedFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "orders.db")
	_, created, err := prepareSqliteFile(path)
	if err != nil || created == nil {
		t.Fatalf("预创建失败：%v", err)
	}
	// 保留原来的目录项，确保新文件在支持复用 inode 的文件系统上仍有不同的身份。
	if err := os.Rename(path, filepath.Join(dir, "original.db")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("替换文件"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeCreatedSqliteFile(path, created); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "替换文件" {
		t.Fatalf("失败清理误删了替换文件：%q, %v", data, err)
	}
}

func TestMongoDriverPreservesAuthenticationDatabase(t *testing.T) {
	for _, test := range []struct{ database, authSource string }{
		{"orders", ""}, {"team+blue", ""}, {"team%2Bblue", ""}, {"team + blue", ""}, {"team+blue", "admin+ops"},
	} {
		config := db.Config{Hostname: "::1", Username: "reader", Database: test.database}
		want := test.database
		if test.authSource != "" {
			want = test.authSource
			config.Params = map[string]string{"authSource": want}
		}
		uri, err := buildMongoURI(config)
		if err != nil {
			t.Fatal(err)
		}
		client := options.Client().ApplyURI(uri)
		if err := client.Validate(); err != nil || client.Auth == nil || client.Auth.AuthSource != want {
			t.Errorf("数据库 %q 认证库错误：%v，期望 %q，错误 %v", test.database, client.Auth, want, err)
		}
	}
}

func TestSQLiteFailedInitializationUsesPreparedFilePath(t *testing.T) {
	for _, raw := range []string{"orders.db", "unused/../orders.db"} {
		t.Run(raw, func(t *testing.T) { checkSQLiteFailureCleanup(t, filepath.FromSlash(raw)) })
	}
}

func checkSQLiteFailureCleanup(t *testing.T, relative string) {
	t.Helper()
	for _, existing := range []bool{false, true} {
		dir := t.TempDir()
		// 保留路径中不存在的中间目录，不能由 filepath.Join 提前消去。
		raw := dir + string(os.PathSeparator) + relative
		target := filepath.Join(dir, "orders.db")
		if existing {
			if err := os.WriteFile(target, []byte("保留"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_, err := (&Sqlite{}).Connect(db.Config{Database: raw, Params: map[string]string{"_busy_timeout": "bad"}})
		if err == nil {
			t.Fatal("无效的驱动参数意外通过")
		}
		data, err := os.ReadFile(target)
		if existing {
			if err != nil || string(data) != "保留" {
				t.Fatalf("已有文件被修改：%q，%v", data, err)
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("失败后仍有预创建文件：%v", err)
		}
	}
}

func TestSQLitePreparedPathMatchesDriverFile(t *testing.T) {
	dir := t.TempDir()
	raw := dir + string(os.PathSeparator) + filepath.FromSlash("unused/../orders.db")
	connection, err := (&Sqlite{}).Connect(db.Config{Database: raw})
	if err != nil {
		if strings.Contains(err.Error(), "requires cgo") || strings.Contains(err.Error(), "CGO_ENABLED=0") {
			t.Skipf("SQLite 文件集成需要 CGO：%v", err)
		}
		t.Fatal(err)
	}
	database := db.NewDB(connection)
	if _, err := database.Execute("CREATE TABLE orders(id INTEGER PRIMARY KEY)"); err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	if err := database.Close(); err != nil {
		t.Fatal(err)
	}
	connection, err = (&Sqlite{}).Connect(db.Config{Database: filepath.Join(dir, "orders.db")})
	if err != nil {
		t.Fatal(err)
	}
	reopened := db.NewDB(connection)
	defer reopened.Close()
	if count, err := reopened.Table("orders").Count(); err != nil || count != 0 {
		t.Fatalf("预创建路径与驱动持久化文件不同：%d, %v", count, err)
	}
}

// 连接池在工作目录变化后打开第二条物理连接，仍须查询初始化时选择的普通文件。
func TestSQLitePoolKeepsRelativeFileAfterDirectoryChange(t *testing.T) {
	for _, name := range []string{"ordinary", "tenant?blue"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if strings.Contains(name, "?") {
				if runtime.GOOS == "windows" {
					t.Skip("Windows 文件名不支持问号")
				}
				dir = filepath.Join(dir, name)
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Chdir(dir)
			// 普通路径的 SQLite URI 参数原本不会交给 SQLite 原生 URI 解析器。
			config := db.Config{Database: "orders.db", MaxOpenConns: 2, MaxIdleConns: 1, Params: map[string]string{"mode": "memory"}}
			connection, err := (&Sqlite{}).Connect(config)
			if err != nil {
				if strings.Contains(err.Error(), "requires cgo") || strings.Contains(err.Error(), "CGO_ENABLED=0") {
					t.Skipf("SQLite 文件集成需要 CGO：%v", err)
				}
				t.Fatal(err)
			}
			database := db.NewDB(connection)
			t.Cleanup(func() { _ = database.Close() })
			settings, err := database.Query("PRAGMA foreign_keys")
			if err != nil || len(settings) != 1 || settings[0]["foreign_keys"] != int64(1) {
				t.Fatalf("文件路径中的问号干扰了驱动参数：%v，%v", settings, err)
			}
			if _, err := database.Execute("CREATE TABLE orders(id INTEGER)"); err != nil {
				t.Fatal(err)
			}
			reserved, err := connection.(*db.SQLConnection).DB.Conn(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer reserved.Close()
			second := t.TempDir()
			t.Chdir(second)
			count, err := database.Table("orders").Count()
			if err != nil || count != 0 {
				t.Fatalf("新池连接未复用原工作目录的数据库：%d，%v", count, err)
			}
			if _, err := os.Lstat(filepath.Join(second, "orders.db")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("切换目录后意外生成另一份文件：%v", err)
			}
		})
	}
}
