//go:build cgo

package migration

import (
	"slices"
	"testing"
)

func TestRollbackSQLiteDistinguishesStoredTimeFromDriverZero(t *testing.T) {
	const first, middle, last = "202612020001_first", "202612020002_middle", "202612020003_last"
	const zero = "0001-01-01T00:00:00Z"
	for _, tc := range []struct {
		name string
		at   any
		want string
	}{
		{"旧文本", "legacy-unknown", "legacy-unknown"},
		{"空文本", "", ""},
		{"合法零时刻", zero, zero},
		{"零日期短格式", "0001-01-01", zero},
		{"空格分隔零时刻带UTC后缀", "0001-01-01 00:00:00Z", zero},
		{"空格分隔零毫秒带UTC后缀", "0001-01-01 00:00:00.000Z", zero},
		{"零时刻带时差", "0001-01-01 08:00:00+08:00", zero},
		{"整数秒", int64(1), "1970-01-01T00:00:01Z"},
		{"整数毫秒", int64(1000000000001), "2001-09-09T01:46:40.001Z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := NewRegistry()
			for _, name := range []string{first, middle, last} {
				if err := registry.Register(mustMigration(t, name, firstChecksum)); err != nil {
					t.Fatal(err)
				}
			}
			database := newSQLiteMigrationDatabase(t)
			store, err := NewDatabaseStore(database)
			if err != nil {
				t.Fatal(err)
			}
			runner, err := NewRunner(registry, store)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := runner.Apply(t.Context()); err != nil {
				t.Fatal(err)
			}
			for name, at := range map[string]any{first: "2026-01-01 12:00:00", middle: tc.at, last: "2026-01-01 10:00:00"} {
				if _, err := database.Execute("UPDATE "+migrationHistoryTable+" SET applied_at=? WHERE name=?", at, name); err != nil {
					t.Fatal(err)
				}
			}
			statuses, err := runner.Status(t.Context())
			if err != nil || len(statuses) != 3 || statuses[1].AppliedAt != tc.want {
				t.Errorf("状态应区分原始无效文本与有效时间：%v，%v", statuses, err)
			}
			want := []string{first, last, middle}
			if tc.name == "旧文本" || tc.name == "空文本" {
				want = []string{last, middle, first}
			}
			result, err := runner.Rollback(t.Context(), 1)
			if err != nil || !slices.Equal(result.Names, want) {
				t.Fatalf("期望回滚 %v，实际 %v，错误 %v", want, result.Names, err)
			}
		})
	}
}
