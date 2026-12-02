package snapshot

import (
	"errors"
	"reflect"
	"testing"
)

type scalarResource int

func (scalarResource) Close() error { return nil }

type arrayResource [2]int

func (*arrayResource) Close() error { return nil }

type mapResource map[string]int

func (*mapResource) Lock()   {}
func (*mapResource) Unlock() {}

type sliceResource []byte

func (sliceResource) Close() error { return nil }

// 资源身份取决于方法集，命名标量和容器也不能被复制成可独立使用的资源。
func TestCopyRejectsResourceIdentityAcrossKinds(t *testing.T) {
	ordinary := map[string]int{"item": 1}
	scalar := scalarResource(1)
	for _, test := range []struct {
		name  string
		value any
	}{
		{"命名整数", scalar},
		{"命名整数指针", &scalar},
		{"命名数组的指针接收者", arrayResource{1, 2}},
		{"命名映射的指针接收者", mapResource{"item": 1}},
		{"命名切片", sliceResource("resource")},
		{"私有标量字段", struct{ resource scalarResource }{scalar}},
		{"映射键", map[scalarResource]string{scalar: "item"}},
		{"已复制映射的资源视图", []any{ordinary, mapResource(ordinary)}},
		{"私有空指针", struct{ resource *scalarResource }{}},
		{"私有空映射", struct{ resource mapResource }{}},
		{"私有空切片", struct{ resource sliceResource }{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if value, err := Copy(test.value); value != nil || !errors.Is(err, ErrUnsupportedValue) {
				t.Fatalf("资源身份绕过了复制边界：%T，%v", value, err)
			}
		})
	}
}

// 公开的 typed nil 不持有资源，保持已有空指针、空映射和空切片的类型语义。
func TestCopyPreservesNilResourceReferences(t *testing.T) {
	for _, input := range []any{(*scalarResource)(nil), (*arrayResource)(nil), mapResource(nil), sliceResource(nil)} {
		value, err := Copy(input)
		if err != nil || reflect.TypeOf(value) != reflect.TypeOf(input) || !reflect.DeepEqual(value, input) {
			t.Errorf("空引用合同改变：%T，%T，%v", value, input, err)
		}
	}
}
