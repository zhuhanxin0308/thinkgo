package openapi

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
	"golang.org/x/text/message"
)

type exactSchemaFailure struct {
	keyword string
	err     error
}

func (e exactSchemaFailure) KeywordPath() []string { return []string{e.keyword} }

func (e exactSchemaFailure) LocalizedString(p *message.Printer) string {
	return p.Sprintf("%s: %v", e.keyword, e.err)
}

type exactLegacyUnique struct{}

type exactLegacyMultipleOf struct {
	native *openapi3.Schema
	exact  *jsonschema.Schema
}

func (rule exactLegacyMultipleOf) Validate(ctx *jsonschema.ValidatorContext, value any) {
	if number, ok := value.(json.Number); ok && !needsExactOpenAPINumbers(number) {
		// 因子和当前值都能沿原路径往返时，保留旧访值器对业务浮点运算的容差。
		converted, _ := number.Float64()
		if err := rule.native.VisitJSONNumber(converted); err != nil {
			ctx.AddError(exactSchemaFailure{keyword: "multipleOf", err: err})
		}
		return
	}
	// 精度敏感的值继续由原编译器判断整倍数，不能因无关字段需要兼容而再次舍入。
	ctx.AddErr(ctx.Validate(rule.exact, value, nil))
}

type exactLegacyReference struct{ jump *jsonschema.Schema }

func (rule exactLegacyReference) Validate(ctx *jsonschema.ValidatorContext, value any) {
	// 通过原生 Ref 保留跨位置跳转；直接以子 Schema 访问祖先会破坏错误路径计算。
	err := ctx.Validate(rule.jump, value, nil)
	if failure, ok := err.(*jsonschema.ValidationError); ok {
		for {
			if _, reference := failure.ErrorKind.(*kind.Reference); !reference || len(failure.Causes) != 1 {
				break
			}
			failure = failure.Causes[0]
		}
		if _, cycle := failure.ErrorKind.(*kind.RefCycle); cycle {
			// 只终止当前实例的同值引用；嵌套值由标准校验器分配不同位置并完整校验。
			return
		}
	}
	ctx.AddErr(err)
}

func (exactLegacyUnique) Validate(ctx *jsonschema.ValidatorContext, value any) {
	items, ok := value.([]any)
	if !ok {
		return
	}
	// 公开钩子没有读取接口；只委托这一条规则，保持业务回调原有的输入类型与一次调用。
	view, err := exactLegacyNumberView(items)
	if err == nil {
		err = openapi3.NewArraySchema().WithUniqueItems(true).VisitJSONArray(view.([]any))
	}
	if err != nil {
		ctx.AddError(exactSchemaFailure{keyword: "uniqueItems", err: err})
	}
}

func exactLegacyNumberView(value any) (any, error) {
	switch value := value.(type) {
	case json.Number:
		return value.Float64()
	case []any:
		out := make([]any, len(value))
		for i, child := range value {
			var err error
			if out[i], err = exactLegacyNumberView(child); err != nil {
				return nil, err
			}
		}
		return out, nil
	case map[string]any:
		out := make(map[string]any, len(value))
		for name, child := range value {
			var err error
			if out[name], err = exactLegacyNumberView(child); err != nil {
				return nil, err
			}
		}
		return out, nil
	default:
		return value, nil
	}
}

type exactLegacyDirection struct {
	properties map[string]string
	direction  string
}

type exactLegacyProperties struct {
	fields     map[string]*jsonschema.Schema
	additional any
}

// 旧访值器按属性名依次校验已声明字段和附加字段，业务格式可观察这个顺序。
func (rule exactLegacyProperties) Validate(ctx *jsonschema.ValidatorContext, value any) {
	object, ok := value.(map[string]any)
	if !ok {
		return
	}
	var extra []string
	for _, name := range slices.Sorted(maps.Keys(object)) {
		child := rule.fields[name]
		if child == nil {
			switch additional := rule.additional.(type) {
			case *jsonschema.Schema:
				child = additional
			case bool:
				if !additional {
					extra = append(extra, name)
				}
			}
		}
		if child != nil {
			ctx.AddErr(ctx.Validate(child, object[name], []string{name}))
		}
		if child != nil || rule.additional != nil {
			ctx.EvaluatedProp(name)
		}
	}
	if len(extra) != 0 {
		ctx.AddError(&kind.AdditionalProperties{Properties: extra})
	}
}

func (rule exactLegacyDirection) Validate(ctx *jsonschema.ValidatorContext, value any) {
	object, ok := value.(map[string]any)
	if !ok {
		return
	}
	for name, keyword := range rule.properties {
		if object[name] != nil {
			ctx.AddError(exactSchemaFailure{keyword: keyword, err: fmt.Errorf("%s 不能包含属性 %q", rule.direction, name)})
		}
	}
}

type exactDiscriminatorBranch struct {
	reference string
	schema    *jsonschema.Schema
}

type exactDiscriminator struct {
	property    string
	mapping     map[string]string
	oneOf       []exactDiscriminatorBranch
	anyOf       []exactDiscriminatorBranch
	directional bool
}

func newExactDiscriminator(source, parent map[string]any, schema *jsonschema.Schema) exactDiscriminator {
	property, _ := source["propertyName"].(string)
	rule := exactDiscriminator{property: property, mapping: make(map[string]string)}
	if mapping, ok := source["mapping"].(map[string]any); ok {
		for name, target := range mapping {
			if ref, ok := target.(string); ok {
				if ref != "" && !strings.Contains(ref, "/") {
					ref = "#/components/schemas/" + ref
				}
				rule.mapping[name] = ref
			}
		}
	}
	rule.oneOf = exactDiscriminatorBranches(parent["oneOf"], schema.OneOf)
	rule.anyOf = exactDiscriminatorBranches(parent["anyOf"], schema.AnyOf)
	return rule
}

func exactDiscriminatorBranches(source any, schemas []*jsonschema.Schema) []exactDiscriminatorBranch {
	values, _ := source.([]any)
	branches := make([]exactDiscriminatorBranch, len(schemas))
	for i, schema := range schemas {
		branches[i].schema = schema
		if i < len(values) {
			if value, ok := values[i].(map[string]any); ok {
				branches[i].reference, _ = value["$ref"].(string)
			}
		}
	}
	return branches
}

func (rule exactDiscriminator) matches(ctx *jsonschema.ValidatorContext, value any) bool {
	var selected string
	if object, ok := value.(map[string]any); ok && rule.property != "" {
		name, ok := object[rule.property].(string)
		if !ok {
			ctx.AddError(exactSchemaFailure{keyword: "discriminator", err: fmt.Errorf("属性 %q 必须存在且为字符串", rule.property)})
			return false
		}
		if len(rule.mapping) > 0 {
			if selected, ok = rule.mapping[name]; !ok {
				ctx.AddError(exactSchemaFailure{keyword: "discriminator", err: fmt.Errorf("属性 %q 没有映射值 %q", rule.property, name)})
				return false
			}
		}
	}
	return rule.validateChoice(ctx, value, selected, rule.oneOf, true) &&
		rule.validateChoice(ctx, value, selected, rule.anyOf, false)
}

func (rule exactDiscriminator) validateChoice(ctx *jsonschema.ValidatorContext, value any, selected string, branches []exactDiscriminatorBranch, one bool) bool {
	if len(branches) == 0 {
		return true
	}
	var matches []int
	var failures []*jsonschema.ValidationError
	for i, branch := range branches {
		if selected != "" && selected != branch.reference {
			continue
		}
		if err := ctx.Validate(branch.schema, value, nil); err != nil {
			failures = append(failures, err.(*jsonschema.ValidationError))
		} else {
			matches = append(matches, i)
			if !one {
				// 旧访值器再次访问首个命中分支，其返回值被忽略，业务格式回调仍可观察本次访问。
				_ = ctx.Validate(branch.schema, value, nil)
				return true
			}
		}
	}
	if one && len(matches) != 1 {
		ctx.AddErrors(failures, &kind.OneOf{Subschemas: matches})
		return false
	} else if one && rule.directional {
		_ = ctx.Validate(branches[matches[0]].schema, value, nil)
	} else if !one {
		ctx.AddErrors(failures, &kind.AnyOf{})
		return false
	}
	return true
}

type exactLegacyApplicators struct {
	body           *jsonschema.Schema
	not            *jsonschema.Schema
	choice         exactDiscriminator
	allOf          []*jsonschema.Schema
	permitsNull    bool
	hasCombination bool
}

// 旧访值器先检查 null、not 和组合，全部通过后才进入本对象的字段规则。
func adaptLegacyApplicators(schema *jsonschema.Schema, source map[string]any, direction string) {
	if source == nil {
		return
	}
	if reference, _ := source["$ref"].(string); reference != "" {
		return
	}
	permitsNull := schema.Types != nil && slices.Contains(schema.Types.ToStrings(), "null")
	var hasCombination bool
	for _, keyword := range []string{"oneOf", "anyOf", "allOf"} {
		if branches, ok := source[keyword].([]any); ok && len(branches) > 0 {
			hasCombination = true
		}
	}
	if !permitsNull && !hasCombination && schema.Not == nil {
		if schema.Types == nil {
			// {} 被标准编译器折叠为 true；旧访问器仍区分空对象和布尔 true。
			schema.Bool = nil
			schema.Extensions = append(schema.Extensions, exactLegacyApplicators{})
		}
		return
	}
	body := *schema
	rule := exactLegacyApplicators{body: &body, not: body.Not, allOf: body.AllOf, permitsNull: permitsNull, hasCombination: hasCombination}
	if len(body.OneOf) != 0 || len(body.AnyOf) != 0 {
		discriminator, _ := source["discriminator"].(map[string]any)
		rule.choice = newExactDiscriminator(discriminator, source, &body)
		rule.choice.directional = direction != ""
	}
	body.Not, body.OneOf, body.AnyOf, body.AllOf = nil, nil, nil, nil
	*schema = jsonschema.Schema{
		Location: body.Location, DraftVersion: body.DraftVersion,
		ReadOnly: body.ReadOnly, WriteOnly: body.WriteOnly,
		Extensions: []jsonschema.SchemaExt{rule},
	}
}

func (rule exactLegacyApplicators) Validate(ctx *jsonschema.ValidatorContext, value any) {
	if value == nil && rule.permitsNull {
		return
	}
	if rule.not != nil && ctx.Validate(rule.not, value, nil) == nil {
		ctx.AddError(&kind.Not{})
		return
	}
	if !rule.choice.matches(ctx, value) {
		return
	}
	var failures []*jsonschema.ValidationError
	for _, branch := range rule.allOf {
		if err := ctx.Validate(branch, value, nil); err != nil {
			failures = append(failures, err.(*jsonschema.ValidationError))
		}
	}
	if len(failures) != 0 {
		ctx.AddErrors(failures, &kind.AllOf{})
		return
	}
	if value == nil {
		if !rule.hasCombination {
			ctx.AddError(exactSchemaFailure{keyword: "type", err: fmt.Errorf("此 Schema 未允许 null")})
		}
		return
	}
	if rule.body != nil {
		ctx.AddErr(ctx.Validate(rule.body, value, nil))
	}
}
