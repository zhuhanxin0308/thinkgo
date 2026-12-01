package context

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

type reviewWarehouse struct{ *reviewPrivateClock }
type reviewCarrier struct{ Receipt string }
type reviewA1 struct {
	*reviewWarehouse
	*reviewCarrier
}
type reviewB1 struct {
	*reviewWarehouse
	*reviewCarrier
}
type reviewA2 struct {
	*reviewA1
	*reviewB1
}
type reviewB2 struct {
	*reviewA1
	*reviewB1
}
type reviewA3 struct {
	*reviewA2
	*reviewB2
}
type reviewB3 struct {
	*reviewA2
	*reviewB2
}
type reviewA4 struct {
	*reviewA3
	*reviewB3
}
type reviewB4 struct {
	*reviewA3
	*reviewB3
}
type reviewA5 struct {
	*reviewA4
	*reviewB4
}

// 五层固定的共享声明，只保留两个指针槽；检查非 nil 深层路径不能替代由浅层静态选中的字段。
func TestReviewProjectionDiamondMatchesNativeSelection(t *testing.T) {
	fourth := jsonTimeSchemaFor(reflect.TypeFor[reviewA4]()).typ
	fifth := jsonTimeSchemaFor(reflect.TypeFor[reviewA5]()).typ
	if fourth != fifth {
		t.Errorf("增加一层同样的共享声明改变了相同胜出字段的编码布局，类型名长度为 %d 和 %d", len(fourth.String()), len(fifth.String()))
	}
	at := time.Date(2026, 7, 25, 0, 30, 0, 0, time.FixedZone("本地", 8*60*60))
	type reviewCarrierTime struct{ Settlement time.Time }
	type report struct {
		*reviewA5
		*reviewWarehouse
		*reviewCarrierTime
	}
	makeReport := func(at time.Time) report {
		left := &reviewA1{&reviewWarehouse{&reviewPrivateClock{at}}, &reviewCarrier{"receipt"}}
		right := &reviewB1{left.reviewWarehouse, left.reviewCarrier}
		root := &reviewA5{reviewA4: &reviewA4{reviewA3: &reviewA3{&reviewA2{left, right}, &reviewB2{left, right}}}}
		return report{root, nil, &reviewCarrierTime{at}}
	}
	want, err := json.Marshal(makeReport(at.UTC()))
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(NormalizeJSONTimes(makeReport(at)))
	if err != nil || string(got) != string(want) {
		t.Fatalf("原生输出与投影不符：%s，期望 %s，错误 %v", got, want, err)
	}
}
