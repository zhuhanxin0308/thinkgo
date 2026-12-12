package httpheader

import (
	"net/http"
	"reflect"
	"testing"
)

func TestRequiresOriginalRepresentation(t *testing.T) {
	for _, test := range []struct {
		name    string
		headers http.Header
		want    bool
	}{
		{"无验证信息", nil, false},
		{"空字段", http.Header{"Content-Digest": {" "}, "ETag": {""}}, false},
		{"弱标签", http.Header{"ETag": {` W/"version" `}}, false},
		{"强标签", http.Header{"etag": {`"version"`}}, true},
		{"多个标签", http.Header{"ETag": {`W/"version"`, `"other"`}}, true},
		{"内容摘要", http.Header{"content-digest": {"sha-256=:fixture:"}}, true},
		{"表示摘要", http.Header{"REPR-DIGEST": {"sha-256=:fixture:"}}, true},
		{"已提供尾部摘要", http.Header{http.TrailerPrefix + "Repr-Digest": {"sha-256=:fixture:"}}, true},
		{"已提供尾部强标签", http.Header{http.TrailerPrefix + "ETag": {`"version"`}}, true},
		{"已提供尾部弱标签", http.Header{http.TrailerPrefix + "ETag": {`W/"version"`}}, false},
		{"声明尾部摘要", http.Header{"Trailer": {"Server-Timing, content-digest"}}, true},
		{"声明尾部标签", http.Header{"Trailer": {"ETag"}}, true},
		{"其他尾部字段", http.Header{"Trailer": {"Server-Timing"}}, false},
		{"相似字段", http.Header{"X-Content-Digest": {"fixture"}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := RequiresOriginalRepresentation(test.headers); got != test.want {
				t.Fatalf("原表示保护判定=%v，期望=%v", got, test.want)
			}
		})
	}
}

func TestRemoveRepresentationValidators(t *testing.T) {
	headers := http.Header{
		"content-digest":                      {"fixture"},
		"REPR-DIGEST":                         {"fixture"},
		"etag":                                {`"version"`},
		http.TrailerPrefix + "Content-Digest": {"fixture"},
		http.TrailerPrefix + "Repr-Digest":    {"fixture"},
		http.TrailerPrefix + "ETag":           {`"version"`},
		"Server-Timing":                       {"app;dur=42"},
	}
	RemoveRepresentationValidators(headers)
	if want := (http.Header{"Server-Timing": {"app;dur=42"}}); !reflect.DeepEqual(headers, want) {
		t.Fatalf("拒绝实体残留验证信息，或删除了无关字段: %v", headers)
	}
}
