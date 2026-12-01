package context

import (
	"encoding/json"
	"testing"
	"time"
)

type reviewPrivateClock struct{ PublicTime time.Time }

type reviewClockDocument struct {
	*reviewPrivateClock
	Updated time.Time
	Blob    []byte
	Routing map[string]any
}

// 已包含普通时间的文档此前会独立复制公开数据；延迟编码不能读到调用方随后的修改。
func TestReviewPrivateProjectionKeepsPublicSnapshot(t *testing.T) {
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("本地", 8*60*60))
	input := &reviewClockDocument{&reviewPrivateClock{at}, at, []byte("A"), map[string]any{"team": "first"}}
	snapshot := NormalizeJSONTimes(input)
	input.Updated = input.Updated.Add(time.Hour)
	input.Blob[0] = 'B'
	input.Routing["team"] = "second"
	wire, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Updated time.Time
		Blob    []byte
		Routing map[string]string
	}
	if err := json.Unmarshal(wire, &got); err != nil {
		t.Fatal(err)
	}
	if got.Updated != at.UTC() || string(got.Blob) != "A" || got.Routing["team"] != "first" {
		t.Fatalf("制作快照后业务更新污染已取得的 JSON：%s", wire)
	}
}

type reviewMutatingValue struct{ change func() }

func (v reviewMutatingValue) MarshalJSON() ([]byte, error) {
	v.change()
	return []byte("true"), nil
}

// 先编码的业务字段更新原始映射，随后提交的同一份响应仍应使用规范化阶段取得的数据。
func TestReviewPrivateProjectionIgnoresChangesDuringResponseEncoding(t *testing.T) {
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("本地", 8*60*60))
	type payment struct {
		*reviewPrivateClock
		Updated time.Time
		Hook    reviewMutatingValue
		Routing map[string]any
	}
	for _, jsonp := range []bool{false, true} {
		data := map[string]any{"team": "first"}
		input := payment{&reviewPrivateClock{at}, at, reviewMutatingValue{func() { data["team"] = "second" }}, data}
		var wire []byte
		if jsonp {
			body := NewResponse().Jsonp("receive", input).GetBody()
			wire = body[len("receive(") : len(body)-len(");")]
		} else {
			wire = NewResponse().Json(input).GetBody()
		}
		var got struct{ Routing map[string]string }
		if err := json.Unmarshal(wire, &got); err != nil || got.Routing["team"] != "first" || data["team"] != "second" {
			t.Errorf("JSONP=%t 响应=%s，回调后输入=%v，错误=%v", jsonp, wire, data, err)
		}
	}
}
