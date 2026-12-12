package configjson

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/snapshot"
)

func TestFileBudgetsIncludeFormattedBytesAndDepth(t *testing.T) {
	for _, delta := range []int{-1, 0, 1} {
		body := []byte("{}" + strings.Repeat(" ", int(MaxFileBytes)-2+delta))
		got, err := ReadFile(body)
		if delta <= 0 && (err != nil || len(got) != 0) || delta > 0 && !errors.Is(err, ErrFileTooLarge) {
			t.Fatalf("文件字节数 %d 的预算错误: %v", len(body), err)
		}
	}
	for _, depth := range []int{snapshot.MaxDepth, snapshot.MaxDepth + 1} {
		body := strings.Repeat(`{"next":`, depth) + "1" + strings.Repeat("}", depth)
		_, err := ReadFile([]byte(body))
		if depth == snapshot.MaxDepth && err != nil || depth > snapshot.MaxDepth && !errors.Is(err, ErrTooDeep) {
			t.Fatalf("叶节点深度 %d 的预算错误: %v", depth, err)
		}
	}
}

func TestSourceAndCacheJSONContracts(t *testing.T) {
	const raw = `{"API":[{"ID":1e309},null]}`
	fileValue, err := ReadFile([]byte(raw))
	if err != nil || !reflect.DeepEqual(fileValue, map[string]any{"api": []any{map[string]any{"id": json.Number("1e309")}, nil}}) {
		t.Fatalf("配置文件未保持精确数字或规范化键: %#v %v", fileValue, err)
	}
	value, err := ReadValue(strings.NewReader(raw))
	if err != nil || !reflect.DeepEqual(value, map[string]any{"API": []any{map[string]any{"ID": json.Number("1e309")}, nil}}) {
		t.Fatalf("环境值未保持原始成员名: %#v %v", value, err)
	}
	for _, invalid := range []string{"", "[", "{", `{"a":}`, `{"k":1,"K":2}`, `{"a":[1}}`, "{} null", "{} ?", "null", "[]", "7"} {
		if _, err := ReadFile([]byte(invalid)); err == nil {
			t.Errorf("接受了非法文件 %q", invalid)
		}
	}
}
