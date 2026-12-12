package db

import (
	"bytes"
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

func TestHavingFieldOwnsInputsAndQueryBranches(t *testing.T) {
	baseValue, low, high := []byte("m"), []byte("a"), []byte("z")
	base := NewDB(&SQLConnection{Builder: &builder.Sqlite{}}).Table("items").
		Where("tenant", 3).Group("label").HavingField("label", "!=", baseValue)
	baseValue[0] = 'b'
	// 即使共享前缀仍有多余的切片容量，兄弟分支也不能覆盖彼此。
	base.havingArgs = slices.Grow(base.havingArgs, 4)
	left := base.Order("label").HavingField("label", ">", low)
	right := base.Limit(2).HavingField("label", "<", high)
	nullBranch := base.HavingField("label", "!=", nil)
	replacement := left.HavingRaw("label = ?", []byte("k"))
	low[0], high[0] = 'j', 'j'

	for _, test := range []struct {
		query    *Query
		having   string
		bindings []string
	}{
		{base, `"label" != ?`, []string{"m"}},
		{left, `"label" != ? AND "label" > ?`, []string{"m", "a"}},
		{right, `"label" != ? AND "label" < ?`, []string{"m", "z"}},
		{nullBranch, `"label" != ? AND "label" IS NOT NULL`, []string{"m"}},
		{replacement, "label = ?", []string{"k"}},
	} {
		for range 2 {
			statement, args, err := test.query.BuildSelectSQL()
			if err != nil || !strings.Contains(statement, " HAVING "+test.having) || len(args) != 1+len(test.bindings) || args[0] != 3 {
				t.Fatalf("SQL/WHERE 参数顺序错误: %q, %v, %v", statement, args, err)
			}
			for i, want := range test.bindings {
				got := args[i+1].([]byte)
				if string(got) != want {
					t.Errorf("HAVING 参数 %d = %q, want %q", i, got, want)
				}
				got[0] = 'x'
			}
		}
	}
}

type havingValuerFailure struct {
	errs []error
}

func (v havingValuerFailure) Value() (driver.Value, error) {
	return nil, v.errs[0]
}

func TestHavingFieldPreservesInputErrors(t *testing.T) {
	database := NewDB(&mockConnection{})
	sentinel := errors.New("custom valuer unavailable")
	base := database.Table("items").Group("label").HavingField("label", ">", []byte("a"))
	fail := base.HavingField("label", "<", havingValuerFailure{errs: []error{sentinel}})
	if _, _, err := fail.BuildSelectSQL(); !errors.Is(err, sentinel) || !errors.Is(err, ErrInvalidQuery) {
		t.Fatalf("原始错误原因丢失: %v", err)
	}
	if statement, args, err := base.BuildSelectSQL(); err != nil || len(args) != 1 || !strings.Contains(statement, " HAVING label > ?") {
		t.Fatalf("失败分支改变了原查询: %q %v %v", statement, args, err)
	}
}

// 复杂绑定仍保留派生时的整组预算；分开调用可先构造查询，但不能在派生时绕过预算。
func TestHavingDerivationPreservesCombinedSnapshotBudget(t *testing.T) {
	value := make([]int, maxDatabaseValueNodes/2)
	query := NewDB(&mockConnection{}).Table("items").Group("label").
		Having("label > ?", value).HavingField("label", "<", value)
	if _, _, err := query.BuildSelectSQL(); err != nil {
		t.Fatalf("独立通过参数验证的条件应能直接构建 SQL: %v", err)
	}
	if _, _, err := query.Order("label").BuildSelectSQL(); !errors.Is(err, ErrInvalidQuery) || !strings.Contains(err.Error(), "节点预算") {
		t.Fatalf("派生查询未遵循原有的整组快照预算: %v", err)
	}
}

func BenchmarkHavingQueryPageBranch(b *testing.B) {
	database := NewDB(&SQLConnection{Builder: &builder.Sqlite{}})
	for _, payload := range []int{0, 8, 1024, 16384} {
		b.Run(fmt.Sprintf("bytes%d", payload), func(b *testing.B) {
			base := database.Table("items").Group("label")
			if payload > 0 {
				value := bytes.Repeat([]byte{'m'}, payload)
				base = base.HavingRaw("label = ? OR label = ?", value, value)
			}
			var page *Query
			b.ReportAllocs()
			for b.Loop() {
				page = base.Field("label").Order("label DESC").Page(2, 20)
			}
			sql, args, err := page.BuildSelectSQL()
			if err != nil || !strings.Contains(sql, "LIMIT 20 OFFSET 20") ||
				(payload == 0 && len(args) != 0) || (payload > 0 && len(args) != 2) {
				b.Fatalf("SQL、绑定或页码不符: %q, %d, %v", sql, len(args), err)
			}
		})
	}
}
