//go:build integration

package db_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/db/connector"
)

var liveSQLSequence atomic.Uint64

func liveSQLConfigFromEnv(driver string) (db.Config, bool) {
	prefix := "THINKGO_LIVE_MYSQL_"
	params := map[string]string{"tls": "false"}
	if driver == "pgsql" {
		prefix = "THINKGO_LIVE_PGSQL_"
		params = map[string]string{"sslmode": "disable"}
	}
	required := []string{"HOST", "PORT", "DATABASE", "USER", "PASSWORD"}
	values := make(map[string]string, len(required))
	for _, suffix := range required {
		value, exists := os.LookupEnv(prefix + suffix)
		if !exists {
			return db.Config{}, false
		}
		values[suffix] = value
	}
	return db.Config{
		Type:         driver,
		Hostname:     values["HOST"],
		Hostport:     values["PORT"],
		Database:     values["DATABASE"],
		Username:     values["USER"],
		Password:     values["PASSWORD"],
		Params:       params,
		Charset:      "utf8mb4",
		MaxOpenConns: 8,
		MaxIdleConns: 4,
	}, true
}

func connectLiveSQL(tb testing.TB, driver string) *db.DB {
	tb.Helper()
	config, configured := liveSQLConfigFromEnv(driver)
	if !configured {
		tb.Skipf("%s 真实服务环境变量未配置", driver)
	}
	var databaseConnector db.Connector
	switch driver {
	case "mysql":
		databaseConnector = &connector.Mysql{}
	case "pgsql":
		databaseConnector = &connector.Pgsql{}
	default:
		tb.Fatalf("不支持的真实 SQL 测试驱动 %q", driver)
	}
	connection, err := databaseConnector.Connect(config)
	if err != nil {
		tb.Fatalf("连接真实 %s 服务失败: %v", driver, err)
	}
	database := db.NewDB(connection)
	tb.Cleanup(func() {
		if closeErr := database.Close(); closeErr != nil {
			tb.Errorf("关闭真实 %s 连接失败: %v", driver, closeErr)
		}
	})
	return database
}

func liveSQLTableName() string {
	return fmt.Sprintf("tg_live_%d_%d_%d", os.Getpid(), time.Now().UnixNano(), liveSQLSequence.Add(1))
}

func createLiveSQLTable(tb testing.TB, database *db.DB, driver string) string {
	tb.Helper()
	table := liveSQLTableName()
	createStatement := fmt.Sprintf(`CREATE TABLE %s (
		id BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY,
		name VARCHAR(128) NOT NULL,
		score INTEGER NOT NULL,
		active BOOLEAN NOT NULL,
		created_at DATETIME(6) NOT NULL
	)`, table)
	if driver == "pgsql" {
		createStatement = fmt.Sprintf(`CREATE TABLE %s (
			id BIGSERIAL PRIMARY KEY,
			name VARCHAR(128) NOT NULL,
			score INTEGER NOT NULL,
			active BOOLEAN NOT NULL,
			created_at TIMESTAMPTZ NOT NULL
		)`, table)
	}
	if _, err := database.Execute(createStatement); err != nil {
		tb.Fatalf("创建真实 %s 测试表失败: %v", driver, err)
	}
	tb.Cleanup(func() {
		if _, err := database.Execute("DROP TABLE IF EXISTS " + table); err != nil {
			tb.Errorf("清理真实 %s 测试表失败: %v", driver, err)
		}
	})
	return table
}

func liveSQLInt64(value interface{}) (int64, error) {
	switch typed := value.(type) {
	case int:
		return int64(typed), nil
	case int32:
		return int64(typed), nil
	case int64:
		return typed, nil
	case []byte:
		return strconv.ParseInt(string(typed), 10, 64)
	case string:
		return strconv.ParseInt(typed, 10, 64)
	default:
		return 0, fmt.Errorf("无法把 %T 转换为 int64", value)
	}
}

func liveSQLText(value interface{}) string {
	if bytes, ok := value.([]byte); ok {
		return string(bytes)
	}
	return fmt.Sprint(value)
}

func assertLiveSQLQueryAndTransactionContract(t *testing.T, driver string) {
	t.Helper()
	database := connectLiveSQL(t, driver)
	table := createLiveSQLTable(t, database, driver)
	instant := time.Date(2026, time.August, 27, 12, 34, 56, 123_000_000, time.UTC)

	insertedID, err := database.Table(table).InsertGetId(map[string]interface{}{
		"name": "Ada", "score": 10, "active": true, "created_at": instant,
	})
	if err != nil {
		t.Fatalf("真实 %s InsertGetId 失败: %v", driver, err)
	}
	id, err := liveSQLInt64(insertedID)
	if err != nil || id < 1 {
		t.Fatalf("真实 %s 回传主键非法: id=%#v err=%v", driver, insertedID, err)
	}

	rows := []map[string]interface{}{
		{"name": "Grace", "score": 20, "active": true, "created_at": instant.Add(time.Second)},
		{"name": "Lin", "score": 30, "active": false, "created_at": instant.Add(2 * time.Second)},
	}
	if affected, insertErr := database.Table(table).InsertAll(rows); insertErr != nil || affected != int64(len(rows)) {
		t.Fatalf("真实 %s 批量写入失败: affected=%d err=%v", driver, affected, insertErr)
	}

	record, err := database.Table(table).WhereField("id", "=", id).Find()
	if err != nil || record == nil || liveSQLText(record["name"]) != "Ada" {
		t.Fatalf("真实 %s 主键读取失败: record=%#v err=%v", driver, record, err)
	}
	if score, scoreErr := liveSQLInt64(record["score"]); scoreErr != nil || score != 10 {
		t.Fatalf("真实 %s 数值映射错误: score=%#v err=%v", driver, record["score"], scoreErr)
	}
	if _, ok := record["created_at"].(time.Time); !ok {
		t.Fatalf("真实 %s 时间映射应为 time.Time，实际为 %T", driver, record["created_at"])
	}

	if affected, updateErr := database.Table(table).WhereField("id", "=", id).Update(map[string]interface{}{"score": 11}); updateErr != nil || affected != 1 {
		t.Fatalf("真实 %s 更新失败: affected=%d err=%v", driver, affected, updateErr)
	}
	var streamed int
	if eachErr := database.Table(table).Order("id ASC").Each(func(row map[string]interface{}) bool {
		streamed++
		return liveSQLText(row["name"]) != ""
	}); eachErr != nil || streamed != 3 {
		t.Fatalf("真实 %s 流式读取失败: rows=%d err=%v", driver, streamed, eachErr)
	}

	rollbackMarker := errors.New("验证事务回滚")
	err = database.Transaction(func(transaction *db.Tx) error {
		_, insertErr := transaction.Table(table).Insert(map[string]interface{}{
			"name": "Rollback", "score": 40, "active": true, "created_at": instant,
		})
		if insertErr != nil {
			return insertErr
		}
		return rollbackMarker
	})
	if !errors.Is(err, rollbackMarker) {
		t.Fatalf("真实 %s 事务回滚未保留业务错误: %v", driver, err)
	}
	if count, countErr := database.Table(table).WhereField("name", "=", "Rollback").Count(); countErr != nil || count != 0 {
		t.Fatalf("真实 %s 回滚记录仍然存在: count=%d err=%v", driver, count, countErr)
	}

	err = database.Transaction(func(transaction *db.Tx) error {
		_, insertErr := transaction.Table(table).Insert(map[string]interface{}{
			"name": "Commit", "score": 50, "active": true, "created_at": instant,
		})
		return insertErr
	})
	if err != nil {
		t.Fatalf("真实 %s 事务提交失败: %v", driver, err)
	}
	if count, countErr := database.Table(table).WhereField("name", "=", "Commit").Count(); countErr != nil || count != 1 {
		t.Fatalf("真实 %s 提交记录不可见: count=%d err=%v", driver, count, countErr)
	}
	if affected, deleteErr := database.Table(table).WhereField("id", "=", id).Delete(); deleteErr != nil || affected != 1 {
		t.Fatalf("真实 %s 删除失败: affected=%d err=%v", driver, affected, deleteErr)
	}
	t.Run("literal_like", func(t *testing.T) {
		assertLiteralLikeRows(t, database, createLiveSQLTable(t, database, driver))
	})
}

// TestLiveMySQLQueryAndTransactionContract 验证真实 MySQL 的主键回传、批量写入、类型映射、流式读取与事务语义。
func TestLiveMySQLQueryAndTransactionContract(t *testing.T) {
	assertLiveSQLQueryAndTransactionContract(t, "mysql")
	t.Run("无符号批量写入", testLiveMySQLUnsignedBatch)
	t.Run("显式主键目录", testMySQLCatalogPrimaryKeys)
}

func testLiveMySQLUnsignedBatch(t *testing.T) {
	config, ok := liveSQLConfigFromEnv("mysql")
	if !ok {
		t.Skip("MySQL 真实服务环境变量未配置")
	}
	const packetBytes = 32 << 10
	config.Params["maxAllowedPacket"] = strconv.Itoa(packetBytes)
	conn, err := (&connector.Mysql{}).Connect(config)
	if err != nil {
		t.Fatal(err)
	}
	database := db.NewDB(conn)
	t.Cleanup(func() { _ = database.Close() })
	table := liveSQLTableName()
	if _, err := database.Execute("CREATE TABLE " + table + " (id BIGINT UNSIGNED PRIMARY KEY, payload BLOB)"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := database.Execute("DROP TABLE " + table); err != nil {
			t.Error(err)
		}
	})
	type externalID uint64
	const first = uint64(math.MaxInt64)
	last := externalID(math.MaxUint64)
	payload := strings.Repeat("x", packetBytes/2)
	row := func(id interface{}) map[string]interface{} {
		return map[string]interface{}{"id": id, "payload": payload}
	}
	query := database.Table(table)
	rows := []map[string]interface{}{row(first), row(first + 1), row(&last)}
	if affected, err := query.InsertAll(rows); err != nil || affected != int64(len(rows)) {
		t.Fatalf("跨包插入无符号主键失败: affected=%d err=%v", affected, err)
	}
	got, err := database.Query("SELECT CAST(id AS CHAR) AS exact_id FROM " + table + " ORDER BY id")
	if err != nil || len(got) != len(rows) {
		t.Fatalf("读取无符号主键失败: rows=%v err=%v", got, err)
	}
	for index, want := range []uint64{first, first + 1, uint64(last)} {
		if raw := liveSQLText(got[index]["exact_id"]); raw != strconv.FormatUint(want, 10) {
			t.Errorf("无符号主键精度丢失: got=%q want=%d", raw, want)
		}
	}
	if affected, err := query.InsertAll([]map[string]interface{}{row(uint64(1)), row(uint64(last))}); err == nil || affected != 0 {
		t.Fatalf("最后一批重复主键必须回滚: affected=%d err=%v", affected, err)
	}
	if count, err := query.Where("id", 1).Count(); err != nil || count != 0 {
		t.Fatalf("回滚后仍可见前批主键: count=%d err=%v", count, err)
	}
}

// TestLivePostgreSQLQueryAndTransactionContract 验证真实 PostgreSQL 的 RETURNING、批量写入、类型映射、流式读取与事务语义。
func TestLivePostgreSQLQueryAndTransactionContract(t *testing.T) {
	t.Run("无时区时间读取", func(t *testing.T) {
		database := connectLiveSQL(t, "pgsql")
		checkWallClockSQLReads(t, database, liveSQLTableName())
		location, err := time.LoadLocation("America/New_York")
		if err != nil {
			t.Fatal(err)
		}
		database.SetLocation(location)
		rows, err := database.QueryContext(t.Context(), "SELECT TIMESTAMPTZ '2026-03-08 02:30:00.123456+00' AS at")
		instant := time.Date(2026, time.March, 8, 2, 30, 0, 123456000, time.UTC)
		if err != nil || len(rows) != 1 || rows[0]["at"] != instant.In(location) {
			t.Fatalf("有偏移量的同一输入应保留绝对时刻: %v, %v", rows, err)
		}
	})
	assertLiveSQLQueryAndTransactionContract(t, "pgsql")
	t.Run("wildcard follows live schema", func(t *testing.T) {
		database := connectLiveSQL(t, "pgsql")
		if err := database.WithConnection(func(conn db.Connection) error {
			conn.(*db.SQLConnection).DB.SetMaxOpenConns(1)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		table := liveSQLTableName()
		if _, err := database.Execute("CREATE TABLE " + table + " (id BIGINT PRIMARY KEY)"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if _, err := database.Execute("DROP TABLE IF EXISTS " + table); err != nil {
				t.Error(err)
			}
		})
		if _, err := database.Execute("INSERT INTO "+table+" (id) VALUES (?)", int64(1)); err != nil {
			t.Fatal(err)
		}
		ctx := t.Context()
		if _, err := database.GetSchemaInfo(ctx, table, true); err != nil {
			t.Fatal(err)
		}
		other := createLiveSQLTable(t, database, "pgsql")
		base := database.Table(table).Where(table+".id", 1).WithContext(ctx)
		queries := map[string]*db.Query{
			"默认":   base,
			"空白星号": base.Field(" * "),
			"默认关联": base.LeftJoin(other, table+".id = "+other+".id"),
			"去重星号": base.Distinct(),
		}
		checkRows := func(afterDDL bool) {
			t.Helper()
			for name, query := range queries {
				check := func(mode string, rows []map[string]interface{}, err error) {
					t.Helper()
					if err != nil || len(rows) != 1 || rows[0]["id"] != int64(1) {
						t.Errorf("%s %s 读取行失败: %v %v", name, mode, rows, err)
						return
					}
					role, exists := rows[0]["role"]
					if exists != afterDDL || afterDDL && role != "reader" {
						t.Errorf("%s %s 未读取当前列定义: %v", name, mode, rows)
					}
				}
				rows, err := query.Select()
				check("Select", rows, err)
				var streamed []map[string]interface{}
				err = query.Each(func(row map[string]interface{}) bool {
					streamed = append(streamed, row)
					return true
				})
				check("Each", streamed, err)
			}
		}
		checkRows(false)
		if _, err := database.Execute("ALTER TABLE " + table + " ADD COLUMN role TEXT DEFAULT 'reader'"); err != nil {
			t.Fatal(err)
		}
		checkRows(true)
	})
}

// TestLivePostgreSQLGeneratedColumnSchema 验证序列列和身份列都能被识别为自动生成。
func TestLivePostgreSQLGeneratedColumnSchema(t *testing.T) {
	t.Run("搜索路径", testPostgresCatalogSearchPath)
	t.Run("主键约束", testPostgresCatalogPrimaryKeys)
	t.Run("域可空性", testPostgresCatalogDomainNullability)
	database := connectLiveSQL(t, "pgsql")
	serialTable := createLiveSQLTable(t, database, "pgsql")
	identityTable := liveSQLTableName()
	if _, err := database.Execute("CREATE TABLE " + identityTable + " (id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY, ordinary BIGINT NOT NULL)"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := database.Execute("DROP TABLE IF EXISTS " + identityTable); err != nil {
			t.Error(err)
		}
	})
	for _, table := range []string{serialTable, identityTable} {
		schema, err := database.GetSchemaInfo(context.Background(), table, true)
		if err != nil {
			t.Fatalf("读取 %s 结构失败: %v", table, err)
		}
		foundID := false
		for _, column := range schema.Columns {
			if column.Name == "id" {
				foundID = true
				if !column.AutoIncrement {
					t.Errorf("%s.id 未标记为自动生成", table)
				}
			} else if column.AutoIncrement {
				t.Errorf("%s.%s 误标记为自动生成", table, column.Name)
			}
		}
		if !foundID {
			t.Errorf("%s 未返回 id 字段", table)
		}
	}
	const cacheIdentity = "live-postgresql-generated-columns"
	content, err := database.ExportSchemaCache(context.Background(), cacheIdentity, []string{serialTable, identityTable})
	if err != nil {
		t.Fatalf("导出 PostgreSQL 结构缓存失败: %v", err)
	}
	reopened := connectLiveSQL(t, "pgsql")
	if err := reopened.LoadSchemaCache(content, cacheIdentity); err != nil {
		t.Fatalf("导入 PostgreSQL 结构缓存失败: %v", err)
	}
	for _, table := range []string{serialTable, identityTable} {
		cached, err := reopened.GetSchemaInfo(context.Background(), table, false)
		if err != nil {
			t.Fatalf("读取 %s 缓存失败: %v", table, err)
		}
		if len(cached.Columns) == 0 || cached.Columns[0].Name != "id" || !cached.Columns[0].AutoIncrement {
			t.Errorf("%s 自动生成列未保留在结构缓存中: %#v", table, cached.Columns)
		}
	}
}
