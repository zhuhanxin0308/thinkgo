//go:build goexperiment.jsonv2

package config

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"reflect"
	"strings"
)

// 交由当前标准库选择字段、映射键和自定义解码器；只收紧有损转换。
func decodeEnvironmentTarget(raw string, _ any, target reflect.Value) error {
	return jsonv2.UnmarshalRead(strings.NewReader(raw), target.Interface(), json.DefaultOptionsV1(),
		json.UnmarshalArrayFromAnyLength(false), jsontext.AllowDuplicateNames(false),
		jsonv2.RejectUnknownMembers(true), jsonv2.WithUnmarshalers(environmentUnmarshalers))
}

var environmentUnmarshalers = jsonv2.UnmarshalFromFunc(func(decoder *jsontext.Decoder, pointer any) error {
	switch decoder.PeekKind() {
	case jsontext.KindNumber:
		// 命名空接口同样可以存储 json.Number，不能先经 float64 舍入。
		dest := reflect.ValueOf(pointer).Elem()
		if dest.Kind() == reflect.Interface && dest.Type().NumMethod() == 0 {
			raw, err := decoder.ReadValue()
			if err == nil {
				dest.Set(reflect.ValueOf(json.Number(raw)))
			}
			return err
		}
	case jsontext.KindNull:
		switch pointer.(type) {
		case json.Unmarshaler, jsonv2.UnmarshalerFrom:
			return errors.ErrUnsupported
		}
		switch reflect.TypeOf(pointer).Elem().Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Interface:
		default:
			return ErrConfigEnvironmentType
		}
	}
	return errors.ErrUnsupported
})
