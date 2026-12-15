package binding

import (
	"bytes"
	"encoding"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/validate"
	"golang.org/x/net/http/httpguts"
)

const (
	maximumDepth            = 64
	maximumFields           = 1024
	maxSliceBindingElements = 65536
)

var (
	ErrDefinition            = errors.New("请求类型定义无效")
	optionalInterface        = reflect.TypeOf((*optionalValue)(nil)).Elem()
	textUnmarshalerInterface = reflect.TypeOf((*encoding.TextUnmarshaler)(nil)).Elem()
	plans                    sync.Map
)

type planKey struct {
	typ         reflect.Type
	root        bool
	addressable bool
}

type nodeCompiler struct {
	output    bool
	nodes     map[planKey]*node
	sensitive map[reflect.Type]bool
}

// elementCycle 区分需要组件引用的容器环和只能编码为 null 的解包环。
type elementCycle uint8

const (
	noElementCycle elementCycle = iota
	collectionCycle
	nullCycle
)

type node struct {
	typ             reflect.Type
	elem            *node
	elementCycle    elementCycle
	schemaErr       error
	fields          []field
	knownFields     map[string]bool
	rawJSONFields   []string
	validator       *validate.Validator
	sources         fwcontext.SourceSelection
	hasBody         bool
	hasForm         bool
	optional        bool
	wrappedOptional bool
	text            bool
	schemaText      bool
	wireTextStruct  bool // 仅用于响应表示；不把结构体的验证规则转换为字符串约束。
	addressable     bool
	binary          bool
	number          bool
	rawJSON         bool
}
type field struct {
	index                            []int
	owner                            reflect.Type
	goName                           string
	name, source, rules, description string
	rootPath                         string
	node                             *node
	defaultValue                     any
	defaultProbe                     *reflect.Value
	hasDefault                       bool
	omitEmpty                        bool
	quoted                           bool
	schemaQuoted                     bool
	optionalParents                  []string
}
type compiledPlan struct {
	root *node
	err  error
}

// ValidateType 预编译请求结构，在启动阶段发现字段冲突和非法规则。
func ValidateType(typ reflect.Type) error {
	_, err := planFor(typ)
	return err
}

func planFor(typ reflect.Type) (*node, error) {
	if typ == nil {
		return nil, fmt.Errorf("%w: 类型为空", ErrDefinition)
	}
	if typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}
	if typ.Kind() != reflect.Struct {
		return nil, fmt.Errorf("%w: 请求必须是结构体", ErrDefinition)
	}
	if cached, ok := plans.Load(typ); ok {
		result := cached.(compiledPlan)
		return result.root, result.err
	}
	result, err := compileRootNode(typ, true, false)
	if err == nil && (result.text || result.optional) {
		err = fmt.Errorf("%w: 请求根类型必须描述对象字段", ErrDefinition)
	}
	actual, _ := plans.LoadOrStore(typ, compiledPlan{result, err})
	stored := actual.(compiledPlan)
	return stored.root, stored.err
}

func (compiler *nodeCompiler) compileNode(typ reflect.Type, root, addressable bool, depth int) (*node, error) {
	addressable = compiler.output && addressable && compiler.addressChangesEncoding(typ)
	key := planKey{typ, root, addressable}
	if cached := compiler.nodes[key]; cached != nil {
		return cached, nil
	}
	if depth > maximumDepth {
		return nil, fmt.Errorf("%w: 类型嵌套过深", ErrDefinition)
	}
	result := &node{typ: typ, addressable: addressable}
	compiler.nodes[key] = result
	if typ == reflect.TypeFor[json.Number]() {
		result.number = true
		return result, nil
	}
	if typ == reflect.TypeFor[json.RawMessage]() {
		result.rawJSON = true
		return result, nil
	}
	if typ.Kind() != reflect.Pointer && reflect.PointerTo(typ).Implements(optionalInterface) {
		result.optional = true
		holder := reflect.New(typ).Interface().(optionalValue)
		native, element := inspectOptionalTypes(holder)
		if native == nil {
			return nil, fmt.Errorf("%w: %s 的零值缺少 Optional 存储", ErrDefinition, typ)
		}
		result.wrappedOptional = native != typ
		return result.withElement(compiler.compileNode(element, false, false, depth+1))
	}
	if typ.Kind() != reflect.Pointer && (typ.PkgPath() != "time" || typ.Name() != "Time") {
		pointer := reflect.PointerTo(typ)
		if pointer.Implements(reflect.TypeFor[json.Marshaler]()) || pointer.Implements(reflect.TypeFor[json.Unmarshaler]()) {
			return nil, fmt.Errorf("%w: 自定义 JSON 类型 %s 无法自动推导字段契约", ErrDefinition, typ)
		}
	}
	result.text = typ.Kind() != reflect.Pointer && reflect.PointerTo(typ).Implements(textUnmarshalerInterface)
	result.schemaText = result.text
	if compiler.output && (scalarJSONKind(typ.Kind()) || collectionJSONKind(typ.Kind())) {
		receiver := typ
		if addressable {
			receiver = reflect.PointerTo(typ)
		}
		if hasStreamJSONEncoder(receiver) {
			return nil, fmt.Errorf("%w: 自定义 JSON 类型 %s 无法自动推导响应契约", ErrDefinition, typ)
		}
		result.schemaText = hasScalarTextEncoder(receiver)
	}
	// 集合的请求和响应形状可以不同。保留元素计划，供未使用文本的方向
	// 描述容器或绑定字段默认值；双向文本编码则不必展开元素。
	if compiler.output && collectionJSONKind(typ.Kind()) {
		if result.text && result.schemaText {
			return result, nil
		}
	} else if result.text || result.schemaText {
		return result, nil
	}
	if typ.Kind() == reflect.Slice && typ.Elem().Kind() == reflect.Uint8 {
		result.binary = true
		element := reflect.PointerTo(typ.Elem())
		if !compiler.output || !(hasScalarTextEncoder(element) || hasStreamJSONEncoder(element) || element.Implements(reflect.TypeFor[json.Marshaler]())) {
			return result, nil
		}
	}
	switch typ.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
		if typ.Kind() == reflect.Map && typ.Key().Kind() != reflect.String {
			return nil, fmt.Errorf("%w: map 键必须是字符串", ErrDefinition)
		}
		elementAddressable := typ.Kind() == reflect.Pointer || typ.Kind() == reflect.Slice || typ.Kind() == reflect.Array && addressable
		return result.withElement(compiler.compileNode(typ.Elem(), root && typ.Kind() == reflect.Pointer, elementAddressable, depth+1))
	case reflect.Struct:
		fields, err := compiler.compileFields(typ, root, addressable, depth, nil, make(map[reflect.Type]bool))
		if err != nil {
			return nil, err
		}
		result.fields = fields
		if len(fields) > maximumFields {
			return nil, fmt.Errorf("%w: 字段过多", ErrDefinition)
		}
		rules, names := make(map[string]string), make(map[string]*field)
		var defaults map[string]any
		// 字段声明在计划发布后保持只读；仅请求体和表单字段进入来源白名单。
		result.knownFields = make(map[string]bool, len(fields))
		if root && !compiler.output {
			result.sources.Fields = &fwcontext.SourceFields{}
		}
		for index := range fields {
			item := &fields[index]
			result.hasBody = result.hasBody || item.source == "body"
			result.hasForm = result.hasForm || item.source == "form"
			if projection := result.sources.Fields; projection != nil {
				// 来源选择与字段计划一同发布，不在每次绑定时重复扫描声明。
				switch item.source {
				case "body":
					result.sources.Body = true
				case "form":
					result.sources.Form = true
				case "query":
					result.sources.Query = true
					projection.Query = append(projection.Query, item.name)
				case "header":
					result.sources.Header = true
					projection.Header = append(projection.Header, item.name)
				case "cookie":
					result.sources.Cookies = true
					projection.Cookies = append(projection.Cookies, item.name)
				}
			}
			if item.source == "body" || item.source == "form" {
				result.knownFields[item.name] = true
			}
			if names[item.name] != nil {
				return nil, fmt.Errorf("%w: 字段名 %q 重复", ErrDefinition, item.name)
			}
			names[item.name] = item
			if item.hasDefault {
				if defaults == nil {
					defaults = make(map[string]any)
				}
				defaults[item.name] = validationFieldValue(item.node, item.defaultValue)
			}
			if underlyingNode(item.node).rawJSON {
				result.rawJSONFields = append(result.rawJSONFields, item.name)
			}
			if item.rules != "" {
				rules[item.name] = item.rules
			}
		}
		if result.hasBody && result.hasForm {
			return nil, fmt.Errorf("%w: JSON 和表单来源不能混用", ErrDefinition)
		}
		if len(rules) > 0 {
			result.validator = validate.NewValidator().SetRules(rules)
			// 匿名字段提升后再验证同层默认值，避免声明顺序影响跨字段规则。
			checked, err := result.validator.Validate(defaults, validate.CollectAllErrors(), validate.WithNonNullPresenceFields(result.rawJSONFields...))
			if err != nil {
				return nil, fmt.Errorf("%w: %v", ErrDefinition, err)
			}
			for _, violation := range checked.Violations() {
				if value, exists := defaults[violation.Field]; exists && !requiresRequestValue(violation, value, names) {
					return nil, fmt.Errorf("%w: 字段 %s 默认值不符合规则 %s", ErrDefinition, names[violation.Field].goName, violation.Rule)
				}
			}
		}
	case reflect.String, reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Float32, reflect.Float64:
	case reflect.Interface:
		// 仅输出允许任意 JSON 值，例如驱动决定类型的分页游标；请求仍要求明确类型。
		if !compiler.output || typ.NumMethod() != 0 {
			return nil, fmt.Errorf("%w: 不支持类型 %s", ErrDefinition, typ)
		}
	default:
		return nil, fmt.Errorf("%w: 不支持类型 %s", ErrDefinition, typ)
	}
	return result, nil
}

func (compiler *nodeCompiler) compileFields(typ reflect.Type, root, addressable bool, depth int, prefix []int, embedded map[reflect.Type]bool) ([]field, error) {
	if embedded[typ] {
		return nil, fmt.Errorf("%w: 匿名字段形成循环", ErrDefinition)
	}
	embedded[typ] = true
	defer delete(embedded, typ)
	var result []field
	for index := 0; index < typ.NumField(); index++ {
		spec := typ.Field(index)
		if spec.Anonymous && (spec.Type == reflect.TypeFor[Input]() || spec.Type == reflect.TypeFor[*Input]()) {
			continue
		}
		jsonTag := spec.Tag.Get("json")
		// Response planning follows the JSON encoder, even for an
		// ignored field that remains available as a named request source.
		if compiler.output && jsonTag == "-" {
			continue
		}
		jsonName := strings.Split(jsonTag, ",")[0]
		if jsonName == "-" {
			hasSource := false
			for _, source := range []string{"path", "query", "header", "cookie", "form"} {
				if _, exists := spec.Tag.Lookup(source); exists {
					hasSource = true
					break
				}
			}
			if !hasSource {
				continue
			}
			jsonName = ""
		}
		if spec.PkgPath != "" {
			if spec.Anonymous {
				return nil, fmt.Errorf("%w: 匿名字段 %s 未导出", ErrDefinition, spec.Name)
			}
			for _, tag := range []string{"json", "validate", "path", "query", "header", "cookie", "form", "default"} {
				if _, exists := spec.Tag.Lookup(tag); exists {
					return nil, fmt.Errorf("%w: 字段 %s 未导出", ErrDefinition, spec.Name)
				}
			}
			continue
		}
		indices := append(append([]int(nil), prefix...), index)
		source, name := "body", jsonName
		if name == "" {
			name = spec.Name
		}
		declared := 0
		for _, candidate := range []string{"path", "query", "header", "cookie", "form"} {
			if value, exists := spec.Tag.Lookup(candidate); exists {
				if !root || value == "" || value == "-" {
					return nil, fmt.Errorf("%w: 字段 %s 来源无效", ErrDefinition, spec.Name)
				}
				source, name = candidate, value
				declared++
			}
		}
		if declared > 1 {
			return nil, fmt.Errorf("%w: 字段 %s 声明多个来源", ErrDefinition, spec.Name)
		}
		if source == "header" {
			if !httpguts.ValidHeaderFieldName(name) {
				return nil, fmt.Errorf("%w: 请求头名称无效", ErrDefinition)
			}
			name = http.CanonicalHeaderKey(name)
		}
		element := spec.Type
		if element.Kind() == reflect.Pointer {
			element = element.Elem()
		}
		if spec.Anonymous && jsonName == "" && declared == 0 && element.Kind() == reflect.Struct {
			children, err := compiler.compileFields(element, root, addressable || spec.Type.Kind() == reflect.Pointer, depth+1, indices, embedded)
			if err != nil {
				return nil, err
			}
			if compiler.output && spec.Type.Kind() == reflect.Pointer {
				// 匿名指针为空时，JSON 编码会省略全部提升字段；保留各层父节点以描述成组出现约束。
				parent := fmt.Sprint(indices)
				for index := range children {
					children[index].optionalParents = append([]string{parent}, children[index].optionalParents...)
				}
			}
			result = append(result, children...)
			continue
		}
		child, err := compiler.compileNode(spec.Type, false, addressable, depth+1)
		if err != nil {
			return nil, fmt.Errorf("字段 %s: %w", spec.Name, err)
		}
		if source != "body" && !validParameterNode(child) {
			return nil, fmt.Errorf("%w: 参数 %s 必须是标量或一维标量数组", ErrDefinition, name)
		}
		item := field{index: indices, owner: typ, goName: spec.Name, name: name, source: source, node: child, rules: spec.Tag.Get("validate"), description: spec.Tag.Get("doc")}
		if root {
			// 根字段的来源和名称在编译时固定；匿名提升字段沿用来源路径，不附加 Go 字段层级。
			item.rootPath = source + "." + name
		}
		for _, option := range strings.Split(spec.Tag.Get("json"), ",")[1:] {
			item.omitEmpty = item.omitEmpty || option == "omitempty" || option == "omitzero"
			if option == "string" && source == "body" {
				leaf := underlyingNode(child)
				kind := leaf.typ.Kind()
				canQuote := !child.optional && (kind == reflect.String || kind >= reflect.Bool && kind <= reflect.Float64)
				item.quoted = canQuote && !child.text
				item.schemaQuoted = item.quoted
				if compiler.output {
					item.schemaQuoted = canQuote && !leaf.schemaText
				}
			}
		}
		if raw, exists := spec.Tag.Lookup("default"); exists {
			item.hasDefault = true
			defaultPlan := child
			if child.optional && child.elem != nil {
				defaultPlan = child.elem
			}
			for defaultPlan.typ.Kind() == reflect.Pointer && defaultPlan.elementCycle != nullCycle && defaultPlan.elem != nil {
				defaultPlan = defaultPlan.elem
			}
			encoded := raw
			if defaultPlan.typ.Kind() == reflect.String && !underlyingNode(child).number || underlyingNode(child).text || underlyingNode(child).binary {
				encoded = strconv.Quote(raw)
			}
			if !json.Valid([]byte(encoded)) {
				return nil, fmt.Errorf("%w: 字段 %s 默认值不是单一 JSON 值", ErrDefinition, spec.Name)
			}
			if underlyingNode(child).rawJSON {
				if strings.TrimSpace(encoded) == "null" {
					item.defaultValue = nil
				} else {
					var compact bytes.Buffer
					if err := json.Compact(&compact, []byte(encoded)); err != nil {
						return nil, fmt.Errorf("%w: 字段 %s 默认值无效", ErrDefinition, spec.Name)
					}
					item.defaultValue = json.RawMessage(compact.Bytes())
				}
			} else {
				decoder := json.NewDecoder(strings.NewReader(encoded))
				decoder.UseNumber()
				if err := decoder.Decode(&item.defaultValue); err != nil {
					return nil, fmt.Errorf("%w: 字段 %s 默认值无效", ErrDefinition, spec.Name)
				}
			}
			probe := reflect.New(spec.Type).Elem()
			state := bindState{}
			state.assign(child, probe, item.defaultValue, item.name, 0)
			if len(state.issues) > 0 {
				return nil, fmt.Errorf("%w: 字段 %s 默认值类型无效", ErrDefinition, spec.Name)
			}
			if item.rules != "" && item.defaultValue != nil {
				if assigned, ok := assignedFloatValue(child, probe); ok {
					validation, err := validate.ValidateRules(map[string]any{item.name: assigned}, map[string]string{item.name: item.rules}, validate.CollectAllErrors())
					if err != nil {
						return nil, fmt.Errorf("%w: 字段 %s 默认值规则无效", ErrDefinition, spec.Name)
					}
					for _, violation := range validation.Violations() {
						if isNumericRangeRule(violation.Rule) {
							return nil, fmt.Errorf("%w: 字段 %s 默认值舍入后不符合规则", ErrDefinition, spec.Name)
						}
					}
				}
			}
			if compiler.output {
				item.defaultProbe = &probe
			}
		}
		result = append(result, item)
		if len(result) > maximumFields {
			return nil, fmt.Errorf("%w: 字段过多", ErrDefinition)
		}
	}
	return result, nil
}

// 只有已声明且尚无值的比较目标可以等到绑定时再判断。日期字面量与
// 同名字段冲突时，沿用验证器的日期解析规则，不能把字面量当作字段。
func requiresRequestValue(violation validate.Violation, value any, fields map[string]*field) bool {
	name := violation.Param
	if violation.Rule == "confirm" && name == "" {
		name = violation.Field + "_confirm"
	}
	target := fields[name]
	if target == nil || target.hasDefault {
		return false
	}
	switch violation.Rule {
	case "confirm":
		// 确认值必须与默认值完全相同，先排除目标类型根本无法接收该值的情况。
		state := bindState{}
		state.assign(target.node, reflect.New(target.node.typ).Elem(), value, name, 0)
		return len(state.issues) == 0 && state.definitionErr == nil
	case "different":
		return true
	case "after", "before", "afterField", "beforeField":
		if (violation.Rule == "after" || violation.Rule == "before") && validDefaultDate(name) {
			return false
		}
		leaf := underlyingNode(target.node)
		return (leaf.text || leaf.rawJSON || leaf.typ.Kind() == reflect.String && !leaf.number) && validDefaultDate(value)
	}
	return false
}

func validDefaultDate(value any) bool {
	result, err := validate.ValidateRules(map[string]any{"value": value}, map[string]string{"value": "date"})
	return err == nil && result.Valid()
}

// withElement 在计划发布前连上元素边。只有新边闭合的环需要标记，
// 链尾的普通节点、已有环和通过结构体字段的递归都保持原有表示。
func (plan *node) withElement(elem *node, err error) (*node, error) {
	plan.elem = elem
	if err != nil {
		return plan, err
	}
	cycle := nullCycle
	for child := elem; child != nil && child.elementCycle == noElementCycle; child = child.elem {
		if !child.optional && child.typ.Kind() != reflect.Pointer {
			cycle = collectionCycle
		}
		if child == plan {
			for member := plan; member.elementCycle == noElementCycle; member = member.elem {
				member.elementCycle = cycle
			}
			break
		}
	}
	return plan, nil
}

// 文本解码器和二进制字段都接收单个字符串，即使底层类型是数组或切片。
func (plan *node) multiValueParameter() bool {
	kind := plan.typ.Kind()
	return !plan.text && !plan.binary && (kind == reflect.Array || kind == reflect.Slice)
}

func validParameterNode(plan *node) bool {
	plan = underlyingNode(plan)
	if plan.rawJSON {
		return false
	}
	if plan.binary {
		return true
	}
	if plan.multiValueParameter() {
		plan = underlyingNode(plan.elem)
	}
	return plan.text || plan.typ.Kind() >= reflect.Bool && plan.typ.Kind() <= reflect.Float64 || plan.typ.Kind() == reflect.String
}
