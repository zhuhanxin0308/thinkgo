package binding

import (
	"encoding/json"
	"net/http"
	"reflect"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
)

func TestPatchSchemaOnlyAppliesToMarkedRequest(t *testing.T) {
	type update struct {
		Input `schema:"patch"`
		Flag  Optional[bool]           `json:"flag"`
		Note  Optional[*string]        `json:"note"`
		Tags  Optional[[]string]       `json:"tags"`
		Meta  Optional[map[string]int] `json:"meta"`
	}
	type ordinary struct {
		Input
		Flag Optional[bool] `json:"flag"`
	}
	for _, test := range []struct {
		input    reflect.Type
		required bool
	}{
		{reflect.TypeFor[update](), true},
		{reflect.TypeFor[ordinary](), false},
	} {
		op, components, err := Operation(test.input, nil, "edit", http.StatusNoContent)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := json.Marshal(map[string]any{
			"openapi": "3.1.0", "info": map[string]string{"title": "API", "version": "1"},
			"paths": map[string]any{"/edit": map[string]any{"patch": op}}, "components": map[string]any{"schemas": components},
		})
		if err != nil {
			t.Fatal(err)
		}
		spec, err := openapi3.NewLoader().LoadFromData(doc)
		if err != nil {
			t.Fatal(err)
		}
		body := spec.Paths.Value("/edit").Patch.RequestBody.Value
		if body.Required != test.required {
			t.Errorf("%s 正文必传标记错误", test.input)
		}
		schema := body.Content["application/json"].Schema.Value
		for _, value := range []map[string]any{{}, {"flag": nil}} {
			if err := schema.VisitJSON(value, openapi3.EnableJSONSchema2020()); (err != nil) != test.required {
				t.Errorf("%s 请求校验不符，输入 %#v，错误 %v", test.input, value, err)
			}
		}
		if test.required {
			for _, field := range []string{"note", "tags", "meta"} {
				if err := schema.VisitJSON(map[string]any{field: nil}, openapi3.EnableJSONSchema2020()); err != nil {
					t.Errorf("可空字段 %s 不能清空，%v", field, err)
				}
			}
		}
	}
	var input update
	if err := Bind(bindingRequest(t, `{"flag":false}`), &input); err != nil || !input.Flag.IsSet() || input.Flag.Value() {
		t.Fatalf("文档生成污染了请求绑定计划 %+v，%v", input, err)
	}
}
