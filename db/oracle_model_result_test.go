package db

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

func TestOracleModelGetterUsesResultName(t *testing.T) {
	database := newCursorProjectionTestDB(t, &oracleUppercaseTestBuilder{}, func(query string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
		if strings.Contains(query, `AS "STATE"`) {
			return []string{"STATE"}, [][]driver.Value{{"active"}}, nil
		}
		return []string{"STATUS"}, [][]driver.Value{{"active"}}, nil
	})
	model := NewModel(database, "users")
	for _, field := range []string{"status", "state"} {
		if err := model.Getter(field, func(value any, _ map[string]any) any {
			return field + ":" + value.(string)
		}); err != nil {
			t.Fatal(err)
		}
	}
	want, err := model.Query().Value("status")
	if err != nil || want != "status:active" {
		t.Fatalf("单列获取器结果错误: %v, %v", want, err)
	}
	var user struct{ Status string }
	if found, err := model.Query().Find(&user); err != nil || !found || user.Status != want {
		t.Errorf("结构体与单列获取器应一致: %+v, %v", user, err)
	}
	rows, err := model.Field("status AS state").SelectMaps()
	if err != nil || len(rows) != 1 || len(rows[0]) != 1 || rows[0]["STATE"] != "state:active" {
		t.Fatalf("获取器应按结果别名原位写回: %#v, %v", rows, err)
	}
}

func TestOracleModelRelationsUseRawKeys(t *testing.T) {
	database := newCursorProjectionTestDB(t, &oracleUppercaseTestBuilder{}, func(query string, args []driver.NamedValue) ([]string, [][]driver.Value, error) {
		// 各表使用不同的键，确保条件绑定的是数据库原值。
		switch {
		case strings.Contains(query, `FROM "USERS"`):
			if strings.Contains(query, `AS "ROLE_KEY"`) {
				return []string{"ID", "ROLE_KEY"}, [][]driver.Value{{int64(7), int64(3)}}, nil
			}
			return []string{"ID"}, [][]driver.Value{{int64(7)}}, nil
		case len(args) == 1 && args[0].Value == int64(7) && strings.Contains(query, `FROM "PROFILES"`):
			return []string{"ID", "USER_ID"}, [][]driver.Value{{int64(20), int64(7)}}, nil
		case len(args) == 1 && args[0].Value == int64(7) && strings.Contains(query, `FROM "USER_ROLE"`):
			if strings.Contains(query, `SELECT "ROLE_ID" FROM`) {
				return []string{"ROLE_ID"}, [][]driver.Value{{int64(3)}}, nil
			}
			return []string{"USER_ID", "ROLE_ID"}, [][]driver.Value{{int64(7), int64(3)}}, nil
		case len(args) == 1 && args[0].Value == int64(3) && strings.Contains(query, `FROM "ROLES"`):
			return []string{"ID"}, [][]driver.Value{{int64(3)}}, nil
		}
		return nil, nil, fmt.Errorf("关联查询或参数错误: %s, %v", query, args)
	})
	users := NewModel(database, "users")
	profiles := NewModel(database, "profiles")
	roles := NewModel(database, "roles")
	display := func(value any, _ map[string]any) any { return value.(int64) + 100 }
	for _, err := range []error{
		users.Getter("id", display),
		profiles.Getter("user_id", display),
		roles.Getter("id", display),
		users.DefineHasOne("profile", profiles, "user_id", "id"),
		users.DefineHasMany("profiles", profiles, "user_id", "id"),
		users.DefineHasOne("role_key", profiles, "user_id", "id"),
		users.DefineBelongsTo("role", roles, "role_key", "id"),
		users.DefineBelongsToMany("roles", roles, "user_role", "user_id", "role_id", "id"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	t.Run("父子键", func(t *testing.T) {
		row, err := users.With("profile", "profiles").FindMap()
		if err != nil {
			t.Fatal(err)
		}
		one, _ := row["profile"].(map[string]any)
		many, _ := row["profiles"].([]map[string]any)
		if row["ID"] != int64(107) || one["USER_ID"] != int64(107) || len(many) != 1 || many[0]["ID"] != int64(20) {
			t.Fatalf("父子记录应先用原值关联，再交付获取器结果: %#v", row)
		}
	})
	t.Run("关联投影", func(t *testing.T) {
		type profile struct{ ID, UserID int64 }
		var user struct {
			ID       int64
			Profile  *profile  `thinkgo:"profile,readonly"`
			Profiles []profile `thinkgo:"profiles,readonly"`
		}
		found, err := users.With("profile", "profiles").Find(&user)
		if err != nil || !found || user.ID != 107 || user.Profile == nil || user.Profile.UserID != 107 || len(user.Profiles) != 1 || user.Profiles[0].ID != 20 {
			t.Fatalf("关联 DTO 应按数据库列名映射: %+v, %v", user, err)
		}
	})
	t.Run("别名与同名关联", func(t *testing.T) {
		row, err := users.With("role_key", "role").Field("id, role_id AS role_key").FindMap()
		role, _ := row["role"].(map[string]any)
		if err != nil || role["ID"] != int64(103) {
			t.Fatalf("反向关联应使用挂载前的投影别名: %#v, %v", row, err)
		}
	})
	t.Run("预加载中间表", func(t *testing.T) {
		row, err := users.With("roles").FindMap()
		items, _ := row["roles"].([]map[string]any)
		if err != nil || len(items) != 1 || items[0]["ID"] != int64(103) {
			t.Fatalf("多对多关联应读取中间表两端的键: %#v, %v", row, err)
		}
	})
	t.Run("立即查询中间表", func(t *testing.T) {
		items, err := users.BelongsToMany(roles, "user_role", "user_id", "role_id", int64(7))
		if err != nil || len(items) != 1 || items[0]["ID"] != int64(103) {
			t.Fatalf("立即查询应读取中间表的关联键: %#v, %v", items, err)
		}
	})
}

func TestModelResultKeysRespectDialectAndExactNames(t *testing.T) {
	t.Run("仅真实的 Oracle 关联允许回退", func(t *testing.T) {
		oracleDB := newCursorProjectionTestDB(t, &oracleUppercaseTestBuilder{}, func(_ string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
			return []string{"ID"}, [][]driver.Value{{int64(7)}}, nil
		})
		pgDB := newCursorProjectionTestDB(t, &builder.Pgsql{}, func(_ string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
			return []string{"user_id", "ID"}, [][]driver.Value{{int64(7), int64(99)}}, nil
		})
		users := NewModel(oracleDB, "users")
		if err := users.DefineHasOne("profile", NewModel(pgDB, "profiles"), "user_id", "id"); err != nil {
			t.Fatal(err)
		}
		if err := users.Getter("id", func(value any, row map[string]any) any {
			row["custom"] = map[string]any{"user_id": value, "ID": int64(88)}
			return value
		}); err != nil {
			t.Fatal(err)
		}
		type detail struct{ ID, UserID int64 }
		var user struct {
			Profile detail `thinkgo:"profile,readonly"`
			Custom  detail `thinkgo:"custom,readonly"`
		}
		found, err := users.With("profile").Find(&user)
		want := detail{UserID: 7}
		if err != nil || !found || user.Profile != want || user.Custom != want {
			t.Fatalf("其他方言子表和自定义投影不能继承父表的大小写规则: %+v, %v", user, err)
		}
	})
	t.Run("精确列即使为 NULL 也优先", func(t *testing.T) {
		database := newCursorProjectionTestDB(t, &oracleUppercaseTestBuilder{}, func(_ string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
			return []string{"id", "ID", "status", "STATUS"}, [][]driver.Value{{nil, int64(8), "exact", "alias"}}, nil
		})
		users := NewModel(database, "users")
		if err := users.Getter("status", func(value any, _ map[string]any) any { return value.(string) + "!" }); err != nil {
			t.Fatal(err)
		}
		if err := users.DefineHasOne("profile", NewModel(database, "profiles"), "user_id", "id"); err != nil {
			t.Fatal(err)
		}
		row, err := users.With("profile").FindMap()
		if err != nil || row["status"] != "exact!" || row["STATUS"] != "alias" || row["id"] != nil {
			t.Fatalf("大写别名不能替代精确列或 NULL 键: %#v, %v", row, err)
		}
	})
	t.Run("其他方言保持大小写敏感", func(t *testing.T) {
		database := newCursorProjectionTestDB(t, &builder.Pgsql{}, func(_ string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
			return []string{"ID", "STATUS"}, [][]driver.Value{{int64(8), "alias"}}, nil
		})
		users := NewModel(database, "users")
		if err := users.Getter("status", func(any, map[string]any) any { t.Fatal("大写别名不能触发小写获取器"); return nil }); err != nil {
			t.Fatal(err)
		}
		const fields = "external_id AS ID, state AS STATUS"
		query := users.Field(fields)
		preload := users.With("profile").Field(fields)
		if err := users.DefineHasOne("profile", NewModel(database, "profiles"), "user_id", "id"); err != nil {
			t.Fatal(err)
		}
		oracleDB := newCursorProjectionTestDB(t, &oracleUppercaseTestBuilder{}, func(_ string, _ []driver.NamedValue) ([]string, [][]driver.Value, error) {
			return nil, nil, errors.New("旧查询不能切换到新连接")
		})
		if err := users.SetDB(oracleDB); err != nil {
			t.Fatal(err)
		}
		if row, err := query.FindMap(); err != nil || row["STATUS"] != "alias" {
			t.Fatalf("大写别名应保持原值: %#v, %v", row, err)
		}
		if _, err := preload.FindMap(); !errors.Is(err, ErrInvalidRelation) {
			t.Fatalf("未投影真实关联键时应拒绝关联: %v", err)
		}
	})
}
