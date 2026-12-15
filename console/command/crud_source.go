package command

import (
	"bytes"
	"go/format"
	"strconv"
	"strings"
	"text/template"
)

func renderCRUDSource(plan *crudPlan) ([]byte, error) {
	return renderCRUDTemplate(crudSourceTemplate, plan)
}

func renderCRUDTestSource(plan *crudPlan) ([]byte, error) {
	return renderCRUDTemplate(crudTestTemplate, plan)
}

// renderCRUDTemplate 将所有用户字符串作为 Go 字符串或标签编码，避免拼接成可执行代码。
func renderCRUDTemplate(source string, plan *crudPlan) ([]byte, error) {
	functions := template.FuncMap{
		"q": strconv.Quote,
		"tag": func(value string) string {
			if strings.ContainsRune(value, '`') {
				return strconv.Quote(value)
			}
			return "`" + value + "`"
		},
		"columnTag": func(field crudField) string { return "thinkgo:" + strconv.Quote(field.Column) },
		"outputTag": func(field crudField) string {
			tag := "json:" + strconv.Quote(field.JSON) + " thinkgo:" + strconv.Quote(field.Column+",readonly")
			if field.description != "" {
				tag += " doc:" + strconv.Quote(field.description)
			}
			return tag
		},
		"columns": func(fields []crudField) string {
			columns := make([]string, len(fields))
			for index, field := range fields {
				columns[index] = field.Column
			}
			return strings.Join(columns, ",")
		},
	}
	compiled, err := template.New("crud").Funcs(functions).Parse(source)
	if err != nil {
		return nil, err
	}
	renderPlan := *plan
	if renderPlan.PackageName == "" {
		renderPlan.PackageName = "api"
	}
	var output bytes.Buffer
	if err := compiled.Execute(&output, &renderPlan); err != nil {
		return nil, err
	}
	return format.Source(output.Bytes())
}

const crudSourceTemplate = `package {{.PackageName}}

import (
	"net/http"
	"github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/binding"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/exception"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
	"github.com/zhuhanxin0308/thinkgo/v3/resource"
	model {{q .ModelImport}}
	{{range .Imports}}{{.Alias}} {{q .Path}}
	{{end}}
)

const {{.Name}}ResourcePath = {{q .Path}}

// {{.Name}}CreateInput 创建{{.Name}}的请求参数。
type {{.Name}}CreateInput struct {
	binding.Input
	{{range .Write}}{{.InputName}} {{.Type}} {{tag .CreateTag}}
	{{end}}
}

// {{.Name}}KeyInput {{.Name}}的资源标识。
type {{.Name}}KeyInput struct {
	binding.Input
	{{.KeyInput}} {{.Key.Type}} {{tag (printf "path:%q json:%q validate:%q" "id" "-" "required")}}
}

// {{.Name}}UpdateInput 更新{{.Name}}的请求参数，仅修改本次提交的字段。
type {{.Name}}UpdateInput struct {
	binding.Input {{tag (printf "schema:%q" "patch")}}
	{{.KeyInput}} {{.Key.Type}} {{tag (printf "path:%q json:%q validate:%q" "id" "-" "required")}}
	{{range .Update}}{{.InputName}} binding.Optional[{{.Type}}] {{tag .UpdateTag}}
	{{end}}
}

// {{.Name}}ListInput 查询{{.Name}}列表的分页参数。
type {{.Name}}ListInput struct {
	binding.Input
	Page int {{tag (printf "query:%q default:%q validate:%q" "page" "1" (printf "between:1,%d" .MaxPage))}}
	PageSize int {{tag (printf "query:%q default:%q validate:%q" "page_size" (printf "%d" .PageSize) (printf "between:1,%d" .MaxPageSize))}}
}

// {{.Name}}Output {{.Name}}的公开资料。
type {{.Name}}Output struct {
	{{range .Read}}{{.Name}} {{.Type}} {{tag (outputTag .)}}
	{{end}}
}

// {{.Name}}CreateRecord 仅提交白名单列，让其他列保留数据库默认值及模型事件行为。
type {{.Name}}CreateRecord struct {
	{{range .Create}}{{.Name}} {{.Type}} {{tag (columnTag .)}}
	{{end}}
}

// {{.Name}} 的字段范围由生成命令选定，五个动作共用同一份定义。
var crud{{.Name}} = resource.CRUD[*model.{{.Name}}, {{.Key.Type}}, {{.Name}}Output]{
	Name: {{q .Name}}, Path: {{.Name}}ResourcePath, Key: {{q .Key.Column}},
	ReadFields: {{q (columns .Read)}}, WriteFields: {{q (columns .Create)}},
}

// Register{{.Name}}Routes 可接收应用路由门面或已配置鉴权的分组。
func Register{{.Name}}Routes(router openapi.RouteRegistrar, registry *openapi.Registry) error {
	return crud{{.Name}}.Register(router, registry, resource.Handlers{
		List: List{{.Name}}, Create: Create{{.Name}}, Read: Read{{.Name}}, Update: Update{{.Name}}, Delete: Delete{{.Name}},
	})
}

// List{{.Name}} 分页查询{{.Name}}。
func List{{.Name}}(input {{.Name}}ListInput, recordModel *model.{{.Name}}) (*db.Paginator[{{.Name}}Output], error) {
	return crud{{.Name}}.List(recordModel, input.Page, input.PageSize)
}

// Read{{.Name}} 查询{{.Name}}详情。
func Read{{.Name}}(input {{.Name}}KeyInput, recordModel *model.{{.Name}}) ({{.Name}}Output, error) {
	return crud{{.Name}}.Read(recordModel, input.{{.KeyInput}})
}

// Create{{.Name}} 创建{{.Name}}。
func Create{{.Name}}(input {{.Name}}CreateInput, request *framework.Request, app *framework.App) ({{.Name}}Output, error) {
	data := {{.Name}}CreateRecord{
		{{range .Write}}{{.Name}}: input.{{.InputName}},
		{{end}}
	}
	return crud{{.Name}}.Create(app, request, &data, &data.{{.Key.Name}})
}

// Update{{.Name}} 仅修改本次提交的{{.Name}}字段。
func Update{{.Name}}(input {{.Name}}UpdateInput, request *framework.Request, app *framework.App) ({{.Name}}Output, error) {
	if {{range $index, $field := .Update}}{{if $index}} && {{end}}!input.{{.InputName}}.IsSet(){{end}} {
		return {{.Name}}Output{}, exception.NewHttpException(http.StatusUnprocessableEntity, "至少提交一个更新字段")
	}
	{{range .Update}}{{if not .Nullable}}if input.{{.InputName}}.IsNull() {
		return {{$.Name}}Output{}, exception.NewHttpException(http.StatusUnprocessableEntity, {{q (printf "字段 %s 不能清空" .Name)}})
	}
	{{end}}{{end}}
	return crud{{.Name}}.Update(app, request, input.{{.KeyInput}}, func(record *model.{{.Name}}) {
		{{range .Update}}if input.{{.InputName}}.IsSet() {
			record.{{.Name}} = input.{{.InputName}}.Value()
		}
		{{end}}
	})
}

// Delete{{.Name}} 删除{{.Name}}。
func Delete{{.Name}}(input {{.Name}}KeyInput, request *framework.Request, app *framework.App) error {
	return crud{{.Name}}.Delete(app, request, input.{{.KeyInput}})
}
`

const crudTestTemplate = `package {{.PackageName}}

import (
	"context"
	"testing"
	"github.com/getkin/kin-openapi/openapi3"
	"github.com/zhuhanxin0308/thinkgo/v3/openapi"
	"github.com/zhuhanxin0308/thinkgo/v3/route"
)

// Test{{.Name}}Routes 验证路由注册与更新请求的正文约束。
func Test{{.Name}}Routes(t *testing.T) {
	registry, err := openapi.NewRegistry(openapi3.Info{Title: {{q .Name}}, Version: "1"})
	if err != nil { t.Fatal(err) }
	router := route.NewRouter()
	if err := Register{{.Name}}Routes(router, registry); err != nil { t.Fatal(err) }
	if err := registry.ValidateRouter(router, {{.Name}}ResourcePath); err != nil { t.Fatal(err) }
	document, err := registry.JSON(context.Background())
	if err != nil { t.Fatal(err) }
	spec, err := openapi3.NewLoader().LoadFromData(document)
	if err != nil { t.Fatal(err) }
	body := spec.Paths.Value({{.Name}}ResourcePath + "/{id}").Patch.RequestBody.Value
	schema := body.Content["application/json"].Schema.Value
	if !body.Required || schema.VisitJSON(map[string]any{}, openapi3.EnableJSONSchema2020()) == nil {
		t.Fatal("更新请求必须至少提交一个可写字段")
	}
}
`
