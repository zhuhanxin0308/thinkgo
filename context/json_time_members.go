package context

import (
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
)

type jsonTimeMember struct {
	index        []int
	field        reflect.StructField
	private      bool
	indirect     bool
	mapIn        bool
	rawIn        bool
	omit         bool
	zeroFirst    bool
	nativeScalar bool
	emptyOnly    bool
}

type jsonTimeSchema struct {
	typ         reflect.Type
	addressable reflect.Type
	ordered     bool
	members     []jsonTimeMember
	err         error
}

var jsonTimeSchemas sync.Map

func jsonTimeSchemaFor(t reflect.Type) *jsonTimeSchema {
	if cached, ok := jsonTimeSchemas.Load(t); ok {
		return cached.(*jsonTimeSchema)
	}
	s, shadowedFormats := jsonTimeMembers(t)
	slots := make([]reflect.StructField, len(s.members))
	for i := range s.members {
		m := &s.members[i]
		field := reflect.StructField{Name: m.field.Name, Tag: m.field.Tag, Type: m.field.Type}
		switch {
		case m.mapIn:
			t := field.Type
			ptr := t.Kind() == reflect.Pointer
			if ptr {
				t = t.Elem()
			}
			field.Type = reflect.MapOf(t.Key(), reflect.TypeFor[jsonTimeFieldView]())
			if ptr {
				field.Type = reflect.PointerTo(field.Type)
			}
		case !m.rawIn && (!m.field.IsExported() || mayProjectJSONTime(field.Type)):
			m.omit = jsonTimeOmits(field.Tag, reflect.ValueOf([]bool{}))
			m.zeroFirst = m.omit && jsonTimeV2 && jsonTimeOmits(field.Tag, reflect.ValueOf(struct{}{}))
			m.nativeScalar = !jsonTimeV2 && jsonTimePointerZeroScalar(field.Type)
			s.ordered = s.ordered || m.nativeScalar && m.omit
			m.emptyOnly = jsonTimeV2 && m.omit && !m.zeroFirst && jsonTimePointerZeroScalar(field.Type)
			if m.emptyOnly {
				// 通过省略回调在原位置检查当前 Go 值；保留原选项顺序，format 仍位于末尾。
				name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
				field.Tag = reflect.StructTag("json:" + strconv.Quote(name+",omitzero,"+options))
			}
			if !m.nativeScalar {
				field.Type = reflect.TypeFor[*jsonTimeOmitView]()
			} else if m.indirect && field.Type.Kind() != reflect.Pointer {
				field.Type = reflect.PointerTo(field.Type)
			}
		}
		if !m.field.IsExported() {
			// 未展开的私有匿名结构仅可能以标签中的显式名字参与编码。
			field.Name = "Value"
		}
		slot := reflect.StructOf([]reflect.StructField{field})
		if m.indirect {
			// 原提升路径经过指针时，nil 应省略成员，非 nil 则使叶字段可寻址。
			slot = reflect.PointerTo(slot)
		}
		slots[i] = reflect.StructField{Name: "Field" + strconv.Itoa(i), Type: slot, Anonymous: true}
	}
	if len(shadowedFormats) > 0 {
		// 标准库在选择胜出字段前检查 format 声明。深一层的 nil 路径只参与声明校验，
		// 不贡献成员，也不调用落选字段的编码器；是否支持该格式仍取决于当前编码选项。
		checks := make([]reflect.StructField, len(shadowedFormats))
		for i, f := range shadowedFormats {
			field := reflect.StructField{Name: "Value", Type: f.Type, Tag: f.Tag}
			if f.IsExported() {
				field.Name = f.Name
			}
			checks[i] = reflect.StructField{
				Name: "Field" + strconv.Itoa(i), Type: reflect.StructOf([]reflect.StructField{field}), Anonymous: true,
			}
		}
		slots = append(slots, reflect.StructField{Name: "Unselected", Type: reflect.PointerTo(reflect.StructOf(checks)), Anonymous: true})
	}
	s.typ = reflect.StructOf(slots)
	hasScalarAddress := false
	for i, m := range s.members {
		if m.nativeScalar && !m.indirect && m.field.Type.Kind() != reflect.Pointer {
			// 旧编码器通过实际字段类型解释 string。可寻址的根交给它原字段指针，
			// 按值传入的根则保留不可寻址字段，允许标准库按自己的规则临时装箱。
			field := slots[i].Type.Field(0)
			field.Type = reflect.PointerTo(field.Type)
			slots[i].Type = reflect.StructOf([]reflect.StructField{field})
			hasScalarAddress = true
		}
	}
	if hasScalarAddress {
		s.addressable = reflect.StructOf(slots)
	}
	stored, _ := jsonTimeSchemas.LoadOrStore(t, s)
	return stored.(*jsonTimeSchema)
}

// 先按真实声明类型广度优先确定胜出字段，再按源码路径排列；不会重建整棵匿名嵌入类型。
func jsonTimeMembers(root reflect.Type) (*jsonTimeSchema, []reflect.StructField) {
	type level struct {
		typ      reflect.Type
		index    []int
		private  bool
		indirect bool
		children bool
	}
	type choice struct {
		member jsonTimeMember
		tagged bool
		tied   bool
	}
	type key struct {
		name     string
		fallback bool
	}
	type formatDeclaration struct {
		key    key
		member jsonTimeMember
	}
	var formats []formatDeclaration
	s := new(jsonTimeSchema)
	queue := []level{{typ: root, children: true}}
	seen := map[reflect.Type]bool{root: true}
	winners := make(map[key]choice)
	for len(queue) != 0 {
		cur := queue[0]
		queue = queue[1:]
		for i := range cur.typ.NumField() {
			f := cur.typ.Field(i)
			if !jsonTimeVisible(f) || f.Tag.Get("json") == "-" {
				continue
			}
			inner := f.Type
			ptr := inner.Kind() == reflect.Pointer
			if ptr {
				inner = inner.Elem()
			}
			expand := expandsJSONTimeField(f)
			index := append(slices.Clone(cur.index), i)
			private := cur.private || !f.IsExported() && ptr
			if expand && inner.Kind() == reflect.Struct {
				if cur.children {
					queue = append(queue, level{inner, index, private, cur.indirect || ptr, !seen[inner]})
				}
				seen[inner] = true
				continue
			}
			if !f.IsExported() && skipsNamedPrivateJSONTimeField(f) {
				continue
			}
			m := jsonTimeMember{field: f, index: index, private: private, indirect: cur.indirect,
				mapIn: expand && inner.Kind() == reflect.Map, rawIn: jsonTimeRawFallback(f, inner)}
			k := key{fallback: m.mapIn || m.rawIn}
			var tagged bool
			if !k.fallback {
				var err error
				k.name, tagged, err = jsonTimeMemberName(f)
				if err != nil && s.err == nil {
					s.err = err
				}
			}
			if strings.Contains(f.Tag.Get("json"), ",format:") {
				formats = append(formats, formatDeclaration{k, m})
			}
			previous, exists := winners[k]
			switch {
			case !exists:
				winners[k] = choice{member: m, tagged: tagged}
			case len(previous.member.index) != len(index):
				// 广度优先保证之前的候选更浅。
			case tagged && !previous.tagged:
				winners[k] = choice{member: m, tagged: true}
			case tagged == previous.tagged:
				previous.tied = true
				winners[k] = previous
			}
		}
	}
	for _, c := range winners {
		if !c.tied {
			s.members = append(s.members, c.member)
		}
	}
	slices.SortFunc(s.members, func(a, b jsonTimeMember) int { return slices.Compare(a.index, b.index) })
	var shadowed []reflect.StructField
	for _, f := range formats {
		winner := winners[f.key]
		if winner.tied || !slices.Equal(winner.member.index, f.member.index) {
			shadowed = append(shadowed, f.member.field)
		}
	}
	return s, shadowed
}

// 单字段标记让实际标准库解释其标签（包括新实现的引号），不调用业务编码器。
func jsonTimeMemberName(f reflect.StructField) (string, bool, error) {
	tag := f.Tag.Get("json")
	if tag == "" {
		return f.Name, false, nil
	}
	name := strings.Repeat("X", len(tag)+1)
	t := reflect.StructOf([]reflect.StructField{{Name: name, Tag: jsonTimeProbeTag(f.Tag), Type: reflect.TypeFor[int]()}})
	v := reflect.New(t).Elem()
	v.Field(0).SetInt(1)
	wire, err := json.Marshal(v.Interface())
	if err != nil {
		return f.Name, false, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(wire, &fields); err != nil {
		return f.Name, false, err
	}
	for field := range fields {
		if field != name {
			return field, true, nil
		}
	}
	return f.Name, false, nil
}
