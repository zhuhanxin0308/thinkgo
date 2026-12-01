//go:build goexperiment.jsonv2

package context

import (
	"encoding"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"reflect"
	"strconv"
	"strings"
)

const jsonTimeV2 = true

func jsonTimeCanStream(t reflect.Type) bool {
	return reflect.PointerTo(t).Implements(reflect.TypeFor[jsonv2.MarshalerTo]())
}

func jsonTimeStreamsValue(v reflect.Value) bool {
	return jsonTimeEncoderType(v).Implements(reflect.TypeFor[jsonv2.MarshalerTo]())
}

func jsonTimeKeepsStream(v reflect.Value) bool {
	return v.Kind() != reflect.Interface && jsonTimeStreamsValue(v) &&
		!containsJSONTime(v, make(map[jsonTimeVisit]struct{}), false)
}

// 新版要求 format 位于末尾。探测的标记类型只使用名称和省略选项，真实字段保留完整标签。
func jsonTimeProbeTag(tag reflect.StructTag) reflect.StructTag {
	prefix, _, found := strings.Cut(tag.Get("json"), ",format:")
	if !found {
		return tag
	}
	if prefix == "-" {
		prefix = "-,"
	}
	return reflect.StructTag("json:" + strconv.Quote(prefix))
}

func jsonTimeRawFallback(f reflect.StructField, t reflect.Type) bool {
	if t != reflect.TypeFor[jsontext.Value]() {
		return false
	}
	// 原始对象和字符串键映射在新版标准库中使用同一展开规则。
	f.Type = reflect.TypeFor[map[string]int]()
	return expandsJSONTimeField(f)
}

// 新实现忽略无法调用方法的具名私有匿名字段，反序列化方法也参与可见性判断。
func skipsNamedPrivateJSONTimeField(f reflect.StructField) bool {
	t := f.Type
	if t.Kind() != reflect.Pointer {
		t = reflect.PointerTo(t)
	}
	for _, method := range jsonTimeEncoderTypes {
		if t.Implements(method) {
			return true
		}
	}
	return t.Implements(reflect.TypeFor[jsonv2.MarshalerTo]()) || t.Implements(reflect.TypeFor[jsonv2.UnmarshalerFrom]()) ||
		t.Implements(reflect.TypeFor[json.Unmarshaler]()) || t.Implements(reflect.TypeFor[encoding.TextUnmarshaler]()) ||
		t.Implements(reflect.TypeFor[interface{ IsZero() bool }]()) && jsonTimeOmits(f.Tag, reflect.ValueOf(struct{}{}))
}

// 流式委托保留当前编码栈，所以业务编码器看到的路径与原结构完全相同。
func (v jsonTimeProjection) MarshalJSONTo(e *jsontext.Encoder) error {
	legacyOmit, _ := jsonv2.GetOption(e.Options(), json.OmitEmptyWithLegacySemantics)
	omitZero, _ := jsonv2.GetOption(e.Options(), jsonv2.OmitZeroStructFields)
	return v.root(legacyOmit, omitZero).MarshalJSONTo(e)
}

func (v jsonTimeFieldView) MarshalJSONTo(e *jsontext.Encoder) error {
	write := func(value any) error { return jsonv2.MarshalEncode(e, value) }
	source := v.value
	for source.IsValid() && source.Kind() == reflect.Interface {
		source = source.Elem()
	}
	if source.IsValid() && source.CanInterface() && jsonTimeStreamsValue(source) {
		if requiresJSONTimeProjection(source, make(map[jsonTimeVisit]bool), v.private, false, jsonTimeCopies{}) {
			// 业务成功写入时完全拥有表示；仅在原地未写 token 并显式回退时投影字段。
			depth := e.StackDepth()
			_, before := e.StackIndex(depth)
			receiver := jsonTimeFieldView{source, v.state, false}
			err := receiver.native().(jsonv2.MarshalerTo).MarshalJSONTo(e)
			if !errors.Is(err, errors.ErrUnsupported) || e.StackDepth() != depth {
				return err
			}
			if _, after := e.StackIndex(depth); after != before {
				return err
			}
			return v.encode(write, true, nil)
		}
	}
	return v.encode(write, false, func(child jsonTimeFieldView) error { return child.MarshalJSONTo(e) })
}

// 新版标准库也识别追加文本接口。流式方法可按值回退，不能靠方法集视为已接管编码。
var jsonTimeEncoderTypes = [...]reflect.Type{
	reflect.TypeFor[json.Marshaler](),
	reflect.TypeFor[encoding.TextMarshaler](), reflect.TypeFor[encoding.TextAppender](),
}
