package openapi

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

var schemaCountFields = map[string]func(*jsonschema.Schema) *int{
	"minLength":     func(s *jsonschema.Schema) *int { return s.MinLength },
	"maxLength":     func(s *jsonschema.Schema) *int { return s.MaxLength },
	"minItems":      func(s *jsonschema.Schema) *int { return s.MinItems },
	"maxItems":      func(s *jsonschema.Schema) *int { return s.MaxItems },
	"minProperties": func(s *jsonschema.Schema) *int { return s.MinProperties },
	"maxProperties": func(s *jsonschema.Schema) *int { return s.MaxProperties },
	"minContains":   func(s *jsonschema.Schema) *int { return s.MinContains },
	"maxContains":   func(s *jsonschema.Schema) *int { return s.MaxContains },
}

// 元 Schema 决定计数是否合法。这里只找超出本机 int 的非负整数，科学记数法不展开指数。
func wideSchemaCount(value any) bool {
	n, ok := value.(json.Number)
	if !ok {
		return false
	}
	if u, err := strconv.ParseUint(n.String(), 10, 64); err == nil {
		return u > math.MaxInt
	}
	digits, power, ok := strings.Cut(canonicalDecimal(n.String()), "e")
	if !ok || digits[0] == '-' || power[0] == '-' {
		return false
	}
	limit := strconv.Itoa(math.MaxInt)
	zeros, err := strconv.Atoi(power)
	if err != nil || zeros > len(limit) {
		return true
	}
	width := len(limit) - zeros
	return len(digits) > width || len(digits) == width && digits > limit[:width]
}

// int 范围内的计数也可能在原生校验器转换成 float64 再写回十进制时发生舍入。
func needsExactCount(value any) bool {
	n, ok := value.(json.Number)
	if !ok {
		return false
	}
	if wideSchemaCount(n) {
		return true
	}
	f, err := n.Float64()
	return err == nil && f >= firstFloat64IntegerWithGaps && !numberRoundTrips(n, f)
}

// 预筛只决定是否需要观察编译队列；注解、默认值或属性名不会因此成为断言。
func containsExactCount(value any) bool {
	return containsSchemaCount(value, needsExactCount)
}

func containsSchemaCount(value any, match func(any) bool) bool {
	switch v := value.(type) {
	case map[string]any:
		for key, child := range v {
			if schemaCountFields[key] != nil && match(child) || containsSchemaCount(child, match) {
				return true
			}
		}
	case []any:
		for _, child := range v {
			if containsSchemaCount(child, match) {
				return true
			}
		}
	}
	return false
}

type exactCountLocation struct{ resource, keyword string }

func (c *exactSchemaCompiler) countVocabulary(sources exactCompilerSources) *jsonschema.Vocabulary {
	if !containsExactCount(c.document) {
		return nil
	}
	return &jsonschema.Vocabulary{
		URL: "urn:thinkgo:exact-schema-count",
		Compile: func(ctx *jsonschema.CompilerContext, object map[string]any) (jsonschema.SchemaExt, error) {
			for key, value := range sources.original(object) {
				field := schemaCountFields[key]
				original, ok := value.(json.Number)
				if field == nil || !ok || !needsExactCount(original) {
					continue
				}
				schema := ctx.Enqueue(nil)
				limit := field(schema)
				if limit == nil {
					continue
				}
				c.hasCount = true
				// 样本来自一份已编码的 JSON 文档，扣除引号或括号后，实际计数严格小于 MaxInt。
				// 保留原比较位置，contains 仍只执行一次，并照常记录每个匹配项。
				if wideSchemaCount(original) {
					*limit = math.MaxInt
				}
				if strings.HasPrefix(key, "min") {
					if c.countMinima == nil {
						c.countMinima = make(map[exactCountLocation]json.Number)
					}
					c.countMinima[exactCountLocation{schema.Location, key}] = original
				}
			}
			return nil, nil
		},
	}
}

type exactCompiledSchema struct {
	*jsonschema.Schema
	countMinima map[exactCountLocation]json.Number
	hasCount    bool
}

func (s *exactCompiledSchema) Validate(value any) error {
	err := s.Schema.Validate(value)
	if failure, ok := err.(*jsonschema.ValidationError); ok && len(s.countMinima) != 0 {
		s.restoreCountErrors(failure)
	}
	return err
}

// 保留原错误树、实例位置与匹配失败的原因；对外错误直接显示文档真正声明的下限。
func (s *exactCompiledSchema) restoreCountErrors(failure *jsonschema.ValidationError) {
	for _, cause := range failure.Causes {
		s.restoreCountErrors(cause)
	}
	var got int
	switch k := failure.ErrorKind.(type) {
	case *kind.MinLength:
		got = k.Got
	case *kind.MinItems:
		got = k.Got
	case *kind.MinProperties:
		got = k.Got
	case *kind.MinContains:
		got = len(k.Got)
	default:
		return
	}
	key := failure.ErrorKind.KeywordPath()[0]
	if minimum, ok := s.countMinima[exactCountLocation{failure.SchemaURL, key}]; ok {
		err := fmt.Errorf("实际计数 %d，要求至少 %s", got, minimum)
		if k, ok := failure.ErrorKind.(*kind.MinContains); ok {
			err = fmt.Errorf("%w，匹配下标 %v", err, k.Got)
		}
		failure.ErrorKind = exactSchemaFailure{keyword: key, err: err}
	}
}
