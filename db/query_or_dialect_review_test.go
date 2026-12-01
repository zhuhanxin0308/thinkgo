//go:build cgo

package db

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

// 业务方言可以把逻辑字段映射到物理列，公开接口允许实现包含不可比较的映射。
type reviewORColumnBuilder struct {
	*builder.Sqlite
	columns map[string]string
}

func (b reviewORColumnBuilder) QuoteIdentifier(field string) string {
	if column, exists := b.columns[field]; exists {
		field = column
	}
	return b.Sqlite.QuoteIdentifier(field)
}

// 已缓存的查询可以复用，新的 OR 分支须按其构建时的方言重新解释完整分组。
func TestReviewORCurrentBuilderSelectsPhysicalColumn(t *testing.T) {
	for _, mode := range []string{"替换不可比较的值", "修改同一指针配置"} {
		t.Run(mode, func(t *testing.T) {
			database, connection := newSQLiteQuoteDatabase(t)
			for _, sql := range []string{
				`CREATE TABLE flags (id INTEGER PRIMARY KEY, legacy TEXT, current_flag TEXT, fallback TEXT)`,
				`INSERT INTO flags VALUES (1, 'hit', '', ''), (2, '', 'hit', ''), (3, '', '', 'yes')`,
			} {
				if _, err := database.ExecuteContext(t.Context(), sql); err != nil {
					t.Fatal(err)
				}
			}
			old := reviewORColumnBuilder{&builder.Sqlite{}, map[string]string{"flag": "legacy"}}
			if mode == "修改同一指针配置" {
				connection.Builder = &old
			} else {
				connection.Builder = old
			}
			base := database.Table("flags").Where("flag", "hit").Field("id").Order("id")
			if mode == "修改同一指针配置" {
				old.columns["flag"] = "current_flag"
			} else {
				connection.Builder = reviewORColumnBuilder{&builder.Sqlite{}, map[string]string{"flag": "current_flag"}}
			}
			branch := base.WhereOr("fallback", "yes")
			for _, test := range []struct {
				query *Query
				want  []map[string]any
			}{
				{base.Distinct(), []map[string]any{{"id": int64(1)}}},
				{branch, []map[string]any{{"id": int64(2)}, {"id": int64(3)}}},
				{branch.Distinct(), []map[string]any{{"id": int64(2)}, {"id": int64(3)}}},
			} {
				got, err := test.query.Select()
				if err != nil || !reflect.DeepEqual(got, test.want) {
					t.Errorf("字段映射改变后返回行 %v，预期 %v，错误 %v", got, test.want, err)
				}
			}
		})
	}
}

// 编译新的 OR 时，先前合法的原始条件或字面 LIKE 仍须通过本次方言的校验。
func TestReviewORRejectsPriorClauseOnBuilderChange(t *testing.T) {
	for _, test := range []struct {
		name    string
		initial func(*Query) *Query
		next    Builder
		cause   error
	}{
		{"Raw", func(q *Query) *Query { return q.WhereRaw(`'\' = ?`, `\`) }, &builder.Mysql{}, ErrInvalidQuery},
		{"LIKE", func(q *Query) *Query { return q.WhereLikeLiteral("name", "_%") }, &literalLikeUnknownBuilder{}, ErrUnsupportedFeature},
	} {
		t.Run(test.name, func(t *testing.T) {
			database, connection := newSQLiteQuoteDatabase(t)
			base := test.initial(database.Table("items"))
			before, _, err := base.BuildSelectSQL()
			if err != nil || !strings.Contains(before, " WHERE ") {
				t.Fatalf("初始方言应接受条件，得到 %q，错误 %v", before, err)
			}
			connection.Builder = test.next
			if _, _, err := base.WhereOr("id", 2).BuildSelectSQL(); !errors.Is(err, test.cause) {
				t.Fatalf("当前方言应拒绝原来的条件，得到 %v", err)
			}
		})
	}
}
