package context

import (
	"testing"
	"time"
)

type auditTimestamps struct {
	Created time.Time `json:"created"`
	hidden  time.Time
}

type auditEnvelope struct{ auditTimestamps }

type ExportedAuditTimes struct {
	Created time.Time `json:"created"`
}

type auditRecord struct {
	auditEnvelope
	Updated time.Time `json:"updated"`
}

// TestJSONTimeEmbeddedValues 验证在具体类型的副本中处理 JSON 可见的嵌入字段。
func TestJSONTimeEmbeddedValues(t *testing.T) {
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("local", 8*60*60))
	local := auditEnvelope{auditTimestamps{at, at}}
	utc := auditEnvelope{auditTimestamps{at.UTC(), at}}
	type tagged struct {
		auditTimestamps `json:"audit"`
	}
	type shadowed struct {
		auditTimestamps
		Created string `json:"created"`
	}
	type omitted struct {
		auditTimestamps `json:"-"`
		Updated         time.Time `json:"updated"`
	}
	type withExportedPointer struct{ *ExportedAuditTimes }
	type withPrivatePointer struct{ *auditTimestamps }
	for _, tc := range []struct {
		name string
		in   any
		want any
	}{
		{"唯一时间", local, utc},
		{"同级普通时间", auditRecord{local, at}, auditRecord{utc, at.UTC()}},
		{"指向外层结构", &auditRecord{local, at}, &auditRecord{utc, at.UTC()}},
		{"集合值", []auditEnvelope{local}, []auditEnvelope{utc}},
		{"映射值", map[string]auditEnvelope{"a": local}, map[string]auditEnvelope{"a": utc}},
		{"显式命名嵌入", tagged{local.auditTimestamps}, tagged{utc.auditTimestamps}},
		{"同名字段遮蔽", shadowed{local.auditTimestamps, "override"}, shadowed{local.auditTimestamps, "override"}},
		{"忽略整个嵌入", omitted{local.auditTimestamps, at}, omitted{local.auditTimestamps, at.UTC()}},
		{"公开匿名指针", withExportedPointer{&ExportedAuditTimes{at}}, withExportedPointer{&ExportedAuditTimes{at.UTC()}}},
		{"空的私有匿名指针", withPrivatePointer{}, withPrivatePointer{}},
	} {
		t.Run(tc.name, func(t *testing.T) { assertJSONTimeResponses(t, tc.in, tc.want) })
	}
	got := NormalizeJSONTimes(&local).(*auditEnvelope)
	if got == &local || got.Created.Location() != time.UTC || got.hidden != at || local.Created != at {
		t.Fatal("嵌入公开时间需要转换于副本中并保留私有字段")
	}
}
