package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

// lockSQLCapture 只记录实际发往 database/sql 的语句，锁所有权语义由现有驱动测试验证。
type lockSQLCapture struct {
	statement string
	arguments []driver.NamedValue
}

func (capture *lockSQLCapture) Connect(context.Context) (driver.Conn, error) { return capture, nil }
func (capture *lockSQLCapture) Driver() driver.Driver                        { return capture }
func (capture *lockSQLCapture) Open(string) (driver.Conn, error)             { return capture, nil }
func (capture *lockSQLCapture) Close() error                                 { return nil }
func (capture *lockSQLCapture) Begin() (driver.Tx, error) {
	return nil, errors.New("本测试不使用事务")
}
func (capture *lockSQLCapture) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (capture *lockSQLCapture) ExecContext(_ context.Context, statement string, arguments []driver.NamedValue) (driver.Result, error) {
	capture.statement = statement
	capture.arguments = append([]driver.NamedValue(nil), arguments...)
	return driver.RowsAffected(1), nil
}

// TestLockOwnerSQLUsesDialectComparison 验证续租与释放按方言精确比较已编码值，并保留参数绑定和到期条件。
func TestLockOwnerSQLUsesDialectComparison(t *testing.T) {
	for _, tc := range []struct {
		dialect     db.Builder
		expressions []string
	}{
		{&oracleCacheBuilder{}, []string{"DBMS_LOB.COMPARE(", "TO_CLOB("}},
		{&builder.Pgsql{}, []string{`COLLATE "C"`}},
		{&builder.Sqlite{}, []string{"COLLATE BINARY"}},
		{&builder.Mysql{}, []string{"USING utf8mb4", "AS BINARY"}},
		{&builder.Sqlsrv{}, []string{"VARBINARY(MAX)", "NVARCHAR(MAX)", "DATALENGTH("}},
	} {
		dialect := tc.dialect
		t.Run(dialect.DialectName(), func(t *testing.T) {
			capture := &lockSQLCapture{}
			pool := sql.OpenDB(capture)
			connection := &db.SQLConnection{DB: pool, Builder: dialect}
			t.Cleanup(func() { _ = connection.Close() })
			backend, err := NewDB(connection, "cache_records")
			if err != nil {
				t.Fatal(err)
			}
			const owner = "owner' OR 1=1 --"
			encodedOwner, err := dbLockOwnerValue(owner)
			if err != nil {
				t.Fatal(err)
			}
			for _, operation := range []func() (bool, error){
				func() (bool, error) { return backend.RenewLock("job", owner, time.Minute) },
				func() (bool, error) { return backend.ReleaseLock("job", owner) },
			} {
				if matched, err := operation(); err != nil || !matched {
					t.Fatalf("锁操作失败: matched=%v err=%v", matched, err)
				}
				for _, expression := range tc.expressions {
					if !strings.Contains(capture.statement, expression) {
						t.Errorf("锁持有者比较缺少方言条件 %q：%s", expression, capture.statement)
					}
				}
				if strings.Contains(capture.statement, owner) || !strings.Contains(capture.statement, "expiry") {
					t.Errorf("锁条件丢失或 owner 未绑定: %s", capture.statement)
				}
				var foundKey, foundOwner bool
				for _, argument := range capture.arguments {
					foundKey = foundKey || argument.Value == dbLockStorageKey("job")
					foundOwner = foundOwner || argument.Value == encodedOwner
				}
				if !foundKey || !foundOwner {
					t.Fatalf("缺少锁键或持有者绑定: %#v", capture.arguments)
				}
			}
		})
	}
}
