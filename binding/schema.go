package binding

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/validate"
)

const schemaDigestBytes = 8

type schemaBuilder struct {
	components    map[string]any
	names         map[*node]string
	output        bool
	documentation Documentation
}

// Operation 从同一输入类型与返回类型导出独立的 OpenAPI 操作 JSON 及可复用组件 JSON。
// 无法用标准 Schema 准确表达的规则保留在 x-thinkgo-validation，运行时仍完整验证。
func Operation(input, output reflect.Type, operationID string, successStatus int) (json.RawMessage, json.RawMessage, error) {
	return operationWithDocumentation(input, output, operationID, successStatus, nil)
}

func operationWithDocumentation(input, output reflect.Type, operationID string, successStatus int, docs Documentation) (json.RawMessage, json.RawMessage, error) {
	if strings.TrimSpace(operationID) == "" || successStatus < http.StatusOK || successStatus >= http.StatusMultipleChoices {
		return nil, nil, fmt.Errorf("%w: 操作标识或成功状态无效", ErrDefinition)
	}
	if output != nil && (successStatus == http.StatusNoContent || successStatus == http.StatusResetContent) {
		return nil, nil, fmt.Errorf("%w: 成功状态 %d 不能声明响应体", ErrDefinition, successStatus)
	}
	plan, err := planFor(input)
	if err != nil {
		return nil, nil, err
	}
	if plan.schemaErr != nil {
		return nil, nil, plan.schemaErr
	}
	builder := schemaBuilder{components: make(map[string]any), names: make(map[*node]string), documentation: docs}
	parameters := make([]any, 0)
	bodyFields := make([]field, 0)
	formFields := make([]field, 0)
	for _, item := range plan.fields {
		item = builder.documentedField(item)
		switch item.source {
		case "body":
			bodyFields = append(bodyFields, item)
		case "form":
			formFields = append(formFields, item)
		default:
			location := item.source
			schema := builder.fieldSchema(item)
			parameter := map[string]any{"name": item.name, "in": location, "required": item.requiredFromClient(), "schema": schema}
			if item.description != "" {
				parameter["description"] = item.description
			}
			if underlyingNode(item.node).multiValueParameter() {
				parameter["style"], parameter["explode"] = "form", true
				if location == "header" || location == "path" {
					parameter["style"], parameter["explode"] = "simple", false
				}
				if location == "cookie" {
					parameter["explode"] = false
				}
			}
			parameters = append(parameters, parameter)
		}
	}
	if len(bodyFields) > 0 && len(formFields) > 0 {
		return nil, nil, fmt.Errorf("%w: JSON 和表单来源不能混用", ErrDefinition)
	}
	document := map[string]any{"operationId": operationID, "parameters": parameters}
	fields, mediaType := bodyFields, "application/json"
	if len(formFields) > 0 {
		fields, mediaType = formFields, "application/x-www-form-urlencoded"
	}
	if len(fields) > 0 {
		bodyPlan := &node{typ: plan.typ, fields: fields}
		required := false
		for _, item := range fields {
			required = required || item.requiredFromClient()
		}
		definition := builder.objectDefinition
		marker, ok := plan.typ.FieldByName("Input")
		if len(bodyFields) > 0 && ok && marker.Anonymous && marker.Type == reflect.TypeFor[Input]() && marker.Tag.Get("schema") == "patch" {
			required = true
			definition = builder.patchDefinition
		}
		media := map[string]any{"schema": builder.componentSchema(bodyPlan, "request_"+mediaType, definition)}
		content := map[string]any{mediaType: media}
		if len(formFields) > 0 {
			content["multipart/form-data"] = media
		}
		document["requestBody"] = map[string]any{"required": required, "content": content}
	}
	response := map[string]any{"description": http.StatusText(successStatus)}
	if output != nil {
		builder.output = true
		outputPlan, err := compileRootNode(output, false, true)
		if err != nil {
			return nil, nil, err
		}
		if outputPlan.schemaErr != nil {
			return nil, nil, outputPlan.schemaErr
		}
		media := "application/json"
		if output == reflect.TypeFor[string]() {
			media = "text/plain"
		}
		response["content"] = map[string]any{media: map[string]any{"schema": builder.schema(outputPlan)}}
	}
	responses := map[string]any{strconv.Itoa(successStatus): response}
	for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity, http.StatusInternalServerError} {
		responses[strconv.Itoa(status)] = map[string]any{"description": http.StatusText(status), "content": map[string]any{"application/json": map[string]any{"schema": errorSchema()}, "text/plain": map[string]any{"schema": map[string]any{"type": "string"}}}}
	}
	document["responses"] = responses
	encoded, err := json.Marshal(document)
	if err != nil {
		return nil, nil, err
	}
	components, err := json.Marshal(builder.components)
	return encoded, components, err
}

func (builder *schemaBuilder) schema(plan *node) map[string]any {
	result := builder.schemaValue(plan)
	if result["$ref"] == nil && builder.documentation != nil {
		// 指针沿用目标类型说明；纯指针环没有最终目标，保留环上具名类型的说明。
		for plan.typ.Kind() == reflect.Pointer && plan.elementCycle != nullCycle {
			plan = plan.elem
		}
		if description := builder.documentation.forType(plan.typ).Description; description != "" {
			result["description"] = description
		}
	}
	return result
}

func (builder *schemaBuilder) schemaValue(plan *node) map[string]any {
	if plan.elementCycle == nullCycle {
		// 只有指针或 Optional 的环不会产生 JSON 容器，所有可编码的有限值最终都为 null。
		return map[string]any{"type": "null"}
	}
	if plan.rawJSON {
		return map[string]any{}
	}
	if plan.number {
		return map[string]any{"type": "number"}
	}
	if plan.optional || plan.typ.Kind() == reflect.Pointer {
		return map[string]any{"anyOf": []any{builder.schema(plan.elem), map[string]any{"type": "null"}}}
	}
	if plan.binarySchema() {
		return map[string]any{"type": []string{"string", "null"}, "contentEncoding": "base64"}
	}
	if plan.schemaText || plan.wireTextStruct {
		result := map[string]any{"type": "string"}
		if plan.typ.PkgPath() == "time" && plan.typ.Name() == "Time" {
			result["format"] = "date-time"
		}
		return result
	}
	switch plan.typ.Kind() {
	case reflect.Interface:
		return map[string]any{}
	case reflect.Struct:
		return builder.componentSchema(plan, "", builder.objectDefinition)
	case reflect.Slice, reflect.Array, reflect.Map:
		if plan.elementCycle == collectionCycle {
			return builder.componentSchema(plan, "", builder.collectionDefinition)
		}
		return builder.collectionDefinition(plan)
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	case reflect.String:
		return map[string]any{"type": "string"}
	case reflect.Float32, reflect.Float64:
		return map[string]any{"type": "number"}
	default:
		result := map[string]any{"type": "integer"}
		bits := plan.typ.Bits()
		if plan.typ.Kind() >= reflect.Uint && plan.typ.Kind() <= reflect.Uint64 {
			result["minimum"] = 0
			result["maximum"] = json.Number(strconv.FormatUint(^uint64(0)>>(64-bits), 10))
		} else {
			// 直接缩减有符号整数的有效位宽，避免无符号转换产生溢出歧义。
			maximum := int64(math.MaxInt64) >> (64 - bits)
			result["minimum"] = json.Number(strconv.FormatInt(-maximum-1, 10))
			result["maximum"] = json.Number(strconv.FormatInt(maximum, 10))
		}
		return result
	}
}

// componentSchema 先登记组件身份再展开子节点，保证同一类型从任意入口都能回到同一引用。
func (builder *schemaBuilder) componentSchema(plan *node, suffix string, definition func(*node) map[string]any) map[string]any {
	name, exists := builder.names[plan]
	if !exists {
		name = schemaComponentName(plan, suffix, builder.output)
		builder.names[plan] = name
		schema := definition(plan)
		if description := builder.documentation.forType(plan.typ).Description; description != "" {
			schema["description"] = description
		}
		builder.components[name] = schema
	}
	return map[string]any{"$ref": "#/components/schemas/" + name}
}

func (builder *schemaBuilder) collectionDefinition(plan *node) map[string]any {
	return builder.collectionSchema(plan, builder.schema(plan.elem))
}

func (builder *schemaBuilder) collectionSchema(plan *node, element map[string]any) map[string]any {
	if plan.typ.Kind() == reflect.Map {
		return map[string]any{"type": []string{"object", "null"}, "additionalProperties": element}
	}
	result := map[string]any{"type": []string{"array", "null"}, "items": element}
	if plan.typ.Kind() == reflect.Array {
		result["type"], result["minItems"], result["maxItems"] = "array", plan.typ.Len(), plan.typ.Len()
	} else if !builder.output {
		result["maxItems"] = maxSliceBindingElements
	}
	return result
}

func (builder *schemaBuilder) objectDefinition(plan *node) map[string]any {
	properties := make(map[string]any)
	object := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	for _, item := range plan.fields {
		properties[item.name] = builder.fieldSchema(item)
	}
	builder.objectPresence(plan, object)
	return object
}

// CRUD 更新处理器允许省略任一字段，但只允许指针、切片和映射清空。
// 仅调整本次请求体的字段副本，保留绑定计划中的 Optional 三态语义。
func (builder *schemaBuilder) patchDefinition(body *node) map[string]any {
	for index, item := range body.fields {
		if !item.node.optional {
			continue
		}
		switch item.node.elem.typ.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Map:
			continue
		}
		body.fields[index].node = item.node.elem
	}
	object := builder.objectDefinition(body)
	object["minProperties"] = 1
	return object
}

func schemaComponentName(plan *node, suffix string, output bool) string {
	var buf strings.Builder
	buf.WriteString(suffix)
	buf.WriteByte('|')
	buf.WriteString(strconv.FormatBool(output))
	if plan.addressable {
		buf.WriteString("|addressable")
	}
	buf.WriteByte('|')
	visited := make(map[reflect.Type]int)
	writeTypeFingerprint(&buf, plan.typ, visited)
	buf.WriteString("|fields:")
	for _, item := range plan.fields {
		buf.WriteString(item.goName)
		buf.WriteByte(':')
		buf.WriteString(item.name)
		buf.WriteByte(':')
		buf.WriteString(item.source)
		buf.WriteByte(':')
		buf.WriteString(item.rules)
		buf.WriteByte(':')
		buf.WriteString(item.description)
		buf.WriteByte(':')
		buf.WriteString(strconv.FormatBool(item.omitEmpty))
		buf.WriteByte(':')
		buf.WriteString(strconv.FormatBool(item.schemaQuoted))
		buf.WriteByte(':')
		buf.WriteString(strconv.FormatBool(item.hasDefault))
		buf.WriteByte(';')
	}
	digest := sha256.Sum256([]byte(buf.String()))
	return "ThinkGo_" + hex.EncodeToString(digest[:schemaDigestBytes])
}

func writeTypeFingerprint(buf *strings.Builder, typ reflect.Type, visited map[reflect.Type]int) {
	if typ == nil {
		buf.WriteString("nil")
		return
	}
	buf.WriteString(typ.Kind().String())
	buf.WriteByte(':')
	buf.WriteString(typ.PkgPath())
	buf.WriteByte('/')
	buf.WriteString(typ.Name())
	buf.WriteByte(':')
	buf.WriteString(typ.String())
	if id, seen := visited[typ]; seen {
		buf.WriteByte('@')
		buf.WriteString(strconv.Itoa(id))
		return
	}
	visited[typ] = len(visited)
	switch typ.Kind() {
	case reflect.Pointer, reflect.Slice:
		buf.WriteByte('[')
		writeTypeFingerprint(buf, typ.Elem(), visited)
		buf.WriteByte(']')
	case reflect.Array:
		buf.WriteByte('[')
		buf.WriteString(strconv.Itoa(typ.Len()))
		buf.WriteByte(']')
		writeTypeFingerprint(buf, typ.Elem(), visited)
	case reflect.Map:
		buf.WriteString("map[")
		writeTypeFingerprint(buf, typ.Key(), visited)
		buf.WriteByte(']')
		writeTypeFingerprint(buf, typ.Elem(), visited)
	case reflect.Struct:
		buf.WriteByte('{')
		for index := 0; index < typ.NumField(); index++ {
			spec := typ.Field(index)
			buf.WriteString(spec.Name)
			buf.WriteByte('@')
			buf.WriteString(spec.PkgPath)
			buf.WriteByte(':')
			buf.WriteString(strconv.FormatBool(spec.Anonymous))
			buf.WriteByte(':')
			buf.WriteString(string(spec.Tag))
			buf.WriteByte('=')
			writeTypeFingerprint(buf, spec.Type, visited)
			buf.WriteByte(';')
		}
		buf.WriteByte('}')
	}
}

func (builder *schemaBuilder) fieldSchema(item field) map[string]any {
	return builder.fieldSchemaWithDocumentation(item, builder.documentation.forType(item.owner))
}

func (builder *schemaBuilder) fieldSchemaWithDocumentation(item field, docs TypeDocumentation) map[string]any {
	if item.description == "" {
		item.description = docs.Fields[item.goName]
	}
	item = builder.documentedField(item)
	plan := item.node
	if ruleRequired(item.rules) {
		plan = underlyingNode(plan)
	}
	inline, exists := docs.Inline[item.goName]
	result := builder.schemaWithInline(plan, inline, exists)
	// 注册表序列化引用时只保存引用和扩展；字段的约束与说明应放在独立 Schema，
	// 让相同组件在其他字段的可空性、默认值及长度规则保持独立。
	if result["$ref"] != nil && (item.rules != "" || item.hasDefault || item.description != "") {
		result = map[string]any{"allOf": []any{result}}
	}
	if ruleRequired(item.rules) {
		result["not"] = map[string]any{"type": "null"}
		kind := builder.validationKind(underlyingNode(item.node))
		nonEmpty := make(map[string]any)
		switch kind {
		case reflect.String:
			if !underlyingNode(item.node).number {
				nonEmpty["minLength"] = 1
			}
		case reflect.Array, reflect.Slice:
			if !underlyingNode(item.node).rawJSON {
				nonEmpty["minItems"] = 1
			}
		case reflect.Map:
			nonEmpty["minProperties"] = 1
		}
		if len(nonEmpty) > 0 {
			entries, _ := result["allOf"].([]any)
			result["allOf"] = append(entries, nonEmpty)
		}
	}
	if item.description != "" {
		result["description"] = item.description
	}
	if item.hasDefault {
		result["default"] = item.defaultValue
	}
	if item.rules == "" {
		return quotedSchema(result, item)
	}
	result["x-thinkgo-validation"] = item.rules
	rules, _ := validate.DescribeRules(item.rules)
	kind := builder.validationKind(underlyingNode(item.node))
	// 相同关键字通过 allOf 取交集。按规则和上下界的声明顺序追加，
	// 不经无序 map，使相同契约的导出内容及 ETag 可重现。
	addConstraint := func(key string, value any) {
		if _, exists := result[key]; exists {
			entries, _ := result["allOf"].([]any)
			result["allOf"] = append(entries, map[string]any{key: value})
		} else {
			result[key] = value
		}
	}
	for _, rule := range rules {
		switch rule.Name {
		case "length":
			keys := []string{"minLength", "maxLength"}
			if kind == reflect.Slice || kind == reflect.Array {
				keys = []string{"minItems", "maxItems"}
			}
			if kind == reflect.Map {
				keys = []string{"minProperties", "maxProperties"}
			}
			if kind != reflect.String && kind != reflect.Slice && kind != reflect.Array && kind != reflect.Map {
				continue
			}
			lower, _ := strconv.Atoi(rule.Arguments[0])
			upper, _ := strconv.Atoi(rule.Arguments[len(rule.Arguments)-1])
			addConstraint(keys[0], lower)
			addConstraint(keys[1], upper)
		case "min", "max", "gt", "lt", "egt", "elt", "between":
			if kind < reflect.Int || kind > reflect.Float64 {
				continue
			}
			switch rule.Name {
			case "min", "egt":
				addConstraint("minimum", jsonRuleNumber(rule.Parameter))
			case "max", "elt":
				addConstraint("maximum", jsonRuleNumber(rule.Parameter))
			case "gt":
				addConstraint("exclusiveMinimum", jsonRuleNumber(rule.Parameter))
			case "lt":
				addConstraint("exclusiveMaximum", jsonRuleNumber(rule.Parameter))
			case "between":
				addConstraint("minimum", jsonRuleNumber(rule.Arguments[0]))
				addConstraint("maximum", jsonRuleNumber(rule.Arguments[1]))
			}
		case "in":
			// 数值集合规则使用原始十进制文本比较，不能无损转换为 JSON Schema 的数值相等。
			if kind != reflect.String && kind != reflect.Bool {
				continue
			}
			values := make([]any, 0, len(rule.Arguments))
			for _, value := range rule.Arguments {
				if kind == reflect.String {
					values = append(values, value)
				} else if kind == reflect.Bool {
					if value == "true" || value == "false" {
						values = append(values, value == "true")
					}
				}
			}
			if len(values) == len(rule.Arguments) {
				addConstraint("enum", values)
			}
		}
	}
	return quotedSchema(result, item)
}

// 自定义集合编码无法保证绑定时的长度、枚举等规则仍适用于响应值。
// 保留原始规则扩展及 required 的非空约束，不为另一种表示推断规则。
func (builder *schemaBuilder) validationKind(plan *node) reflect.Kind {
	if builder.output && collectionJSONKind(plan.typ.Kind()) && (plan.text || plan.schemaText) {
		return reflect.Invalid
	}
	if plan.binarySchema() || plan.schemaText {
		return reflect.String
	}
	if plan.number {
		return reflect.Float64
	}
	return plan.typ.Kind()
}

// 输入已经由验证器判定为有限十进制。这里只修正 JSON 的书写形式，保留有效数字和指数。
func jsonRuleNumber(literal string) json.Number {
	sign := ""
	if literal[0] == '-' || literal[0] == '+' {
		if literal[0] == '-' {
			sign = "-"
		}
		literal = literal[1:]
	}
	exponent := ""
	if index := strings.IndexAny(literal, "eE"); index >= 0 {
		literal, exponent = literal[:index], literal[index:]
	}
	integer, fraction, _ := strings.Cut(literal, ".")
	integer = strings.TrimLeft(integer, "0")
	if integer == "" {
		integer = "0"
	}
	if fraction != "" {
		fraction = "." + fraction
	}
	return json.Number(sign + integer + fraction + exponent)
}

func underlyingNode(plan *node) *node {
	for plan != nil && (plan.optional || plan.typ.Kind() == reflect.Pointer) && plan.elem != nil && plan.elementCycle != nullCycle {
		plan = plan.elem
	}
	return plan
}
func ruleRequired(specification string) bool {
	if specification == "" {
		return false
	}
	rules, _ := validate.DescribeRules(specification)
	for _, rule := range rules {
		if rule.Name == "required" {
			return true
		}
	}
	return false
}
func errorSchema() map[string]any {
	return map[string]any{"type": "object", "required": []string{"code", "msg", "data"}, "properties": map[string]any{
		"code": map[string]any{"type": "integer"}, "msg": map[string]any{"type": "string"}, "data": map[string]any{},
	}}
}
