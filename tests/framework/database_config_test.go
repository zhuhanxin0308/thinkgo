package framework_test

import (
	"errors"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

// 业务侧生成的结构缓存必须与框架启动时解析出的数据库身份一致。
func TestApplicationDatabaseSchemaIdentity(t *testing.T) {
	app := framework.NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })

	connection := map[string]any{
		"type": "pgsql", "hostname": "db.example", "database": "shop",
		"prefix": "api_", "params": map[string]any{"sslmode": "verify-full"},
	}
	if err := app.Config().Set("database.connections.primary", connection); err != nil {
		t.Fatal(err)
	}
	want := db.SchemaCacheIdentity(db.Config{
		Type: "pgsql", Hostname: "db.example", Database: "shop",
		Prefix: "api_", Params: map[string]string{"sslmode": "verify-full"},
	})
	got, err := app.DatabaseSchemaIdentity("primary")
	if err != nil || got != want {
		t.Fatalf("结构缓存身份不一致，实际 %q，期望 %q，错误 %v", got, want, err)
	}

	if err := app.Config().Set("database.auto_timestamp", "unknown"); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DatabaseSchemaIdentity("primary"); !errors.Is(err, db.ErrInvalidDatabaseConfig) {
		t.Fatalf("生成结构缓存时应校验数据库全局配置，实际错误 %v", err)
	}
}

// 发布检查依赖根包入口和数据库配置错误的身份，不能只匹配错误文案。
func TestMongoProductionTLSContract(t *testing.T) {
	for _, params := range []any{nil, map[string]string{"ssl": "true"}, map[string]any{"TLS": "true"}} {
		if err := framework.ValidateMongoProductionTLS(params); err != nil {
			t.Fatalf("合法参数 %v 被拒绝，错误 %v", params, err)
		}
	}
	for _, params := range []any{
		map[string]any{"tls": false},
		map[string]string{"tls": "false"},
		map[string]string{"tls": "true", "ssl": "true"},
		map[string]string{"tlsAllowInvalidCertificates": "true"},
		map[string]string{"tlsAllowInvalidHostnames": "true"},
	} {
		if err := framework.ValidateMongoProductionTLS(params); !errors.Is(err, db.ErrInvalidDatabaseConfig) {
			t.Fatalf("参数 %v 应返回数据库配置错误，实际 %v", params, err)
		}
	}
}
