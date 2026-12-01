package openapi

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"reflect"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

// 逐个注册文档提到的格式，使未知格式继续保持注解语义，而非启用另一套内置规则。
func registerExactSchemaFormats(compiler *jsonschema.Compiler, value any) {
	switch value := value.(type) {
	case map[string]any:
		if format, ok := value["format"].(string); ok && format != "" {
			compiler.RegisterFormat(&jsonschema.Format{Name: format, Validate: exactSchemaFormat(format, false, false)})
		}
		for _, child := range value {
			registerExactSchemaFormats(compiler, child)
		}
	case []any:
		for _, child := range value {
			registerExactSchemaFormats(compiler, child)
		}
	}
}

func exactSchemaFormat(name string, legacy, integerSchema bool) func(any) error {
	return func(value any) error {
		if text, ok := value.(string); ok {
			if validator := openapi3.SchemaStringFormats[name]; validator != nil {
				return validator.Validate(text)
			}
			return nil
		}
		number := exactSchemaRational(value)
		if number == nil {
			return nil
		}
		if (!legacy && number.IsInt()) || (legacy && integerSchema) {
			if validator := openapi3.SchemaIntegerFormats[name]; validator != nil {
				if !number.IsInt() || !number.Num().IsInt64() {
					return fmt.Errorf("格式 %q 的数值超出 int64 范围", name)
				}
				return validator.Validate(number.Num().Int64())
			}
			if legacy {
				return nil
			}
		}
		if validator := openapi3.SchemaNumberFormats[name]; validator != nil {
			converted, _ := number.Float64()
			if math.IsInf(converted, 0) {
				return fmt.Errorf("格式 %q 的数值超出有限 float64 范围", name)
			}
			return validator.Validate(converted)
		}
		return nil
	}
}

func exactSchemaRational(value any) *big.Rat {
	if number, ok := value.(json.Number); ok {
		result, _ := new(big.Rat).SetString(number.String())
		return result
	}
	if value == nil {
		return nil
	}
	number := reflect.ValueOf(value)
	switch number.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return new(big.Rat).SetInt64(number.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return new(big.Rat).SetUint64(number.Uint())
	case reflect.Float32, reflect.Float64:
		return new(big.Rat).SetFloat64(number.Float())
	default:
		return nil
	}
}
