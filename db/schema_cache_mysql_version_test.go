package db

import (
	"encoding/json"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

func TestMySQLSchemaCacheRejectsStaleKeyMetadata(t *testing.T) {
	conn, rec := newRecordingHardeningSQLConnection(t)
	conn.Builder = builder.NewMysql(1 << 20)
	database := NewDB(conn)
	cache := schemaCacheEnvelope{Identity: "shop", Dialect: "mysql", Version: 1, Tables: []TableSchema{{Table: "items", Columns: []SchemaColumn{{Name: "code", DataType: "int", PrimaryKey: true}}}}}
	load := func() error {
		content, err := json.Marshal(cache)
		if err != nil {
			t.Fatal(err)
		}
		return database.LoadSchemaCache(content, cache.Identity)
	}
	if err := load(); err == nil {
		t.Fatal("不能采用旧 MySQL 缓存")
	}
	exported, err := database.ExportSchemaCache(t.Context(), cache.Identity, nil)
	var envelope schemaCacheEnvelope
	if err != nil || json.Unmarshal(exported, &envelope) != nil || envelope.Version != 2 {
		t.Fatalf("MySQL 导出版本错误: %s, %v", exported, err)
	}
	cache.Version = 2
	cache.Tables[0].Columns[0].PrimaryKey = false
	if err := load(); err != nil {
		t.Fatal(err)
	}
	cache.Version = 1
	cache.Tables[0].Columns[0].PrimaryKey = true
	if err := load(); err == nil {
		t.Fatal("旧文件不能覆盖新版缓存")
	}
	info, err := database.GetSchemaInfo(t.Context(), "items", false)
	if err != nil || len(info.Columns) != 1 || info.Columns[0].PrimaryKey || rec.recordedQuery() != "" {
		t.Fatalf("新版主键元数据未保留: %+v, %v", info, err)
	}
}
