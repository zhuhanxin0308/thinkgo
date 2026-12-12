package command

import (
	_ "embed"
	"fmt"
	"go/format"
	"path/filepath"
)

const scaffoldGoVersion = "1.27.4"

func projectSources(module string) (map[string][]byte, error) {
	sources := nativeApplicationBuildSources("index")
	for name, source := range projectGlobalSources {
		sources[filepath.Join("app", name)] = source
	}
	sources["go.mod"] = "module " + module + "\n\ngo " + scaffoldGoVersion + "\n"
	sources["main.go"] = projectMainSource
	sources["main_test.go"] = projectTestSource
	sources[filepath.Join("cmd", "think", "main.go")] = projectConsoleSource
	sources[filepath.Join("cmd", "think", "runtime.go")] = fmt.Sprintf(projectRuntimeConsoleSource, module)
	sources[filepath.Join("app", "index", "view", "index.html")] = nativeApplicationWelcomeView("index")
	sources[filepath.Join("app", "lang", "zh-cn.json")] = "{\n    \"welcome\": \"欢迎使用 ThinkGo\"\n}\n"
	sources[filepath.Join("public", "robots.txt")] = "User-agent: *\nDisallow:\n"
	sources[".gitignore"] = "/dist/\n/runtime/\n.env\n.env.*\n"
	for name, content := range projectConfigSources {
		sources[filepath.Join("config", name+".json")] = content + "\n"
	}
	result := make(map[string][]byte, len(sources))
	for path, source := range sources {
		content := []byte(source)
		if filepath.Ext(path) == ".go" {
			var err error
			content, err = format.Source(content)
			if err != nil {
				return nil, fmt.Errorf("项目模板 %s 无法编译: %w", path, err)
			}
		}
		result[path] = content
	}
	return result, nil
}

//go:embed projecttemplates/http_main.go.tmpl
var projectMainSource string

//go:embed projecttemplates/console_main.go.tmpl
var projectConsoleSource string

//go:embed projecttemplates/console_runtime.go.tmpl
var projectRuntimeConsoleSource string

//go:embed projecttemplates/project_test.go.tmpl
var projectTestSource string

var projectConfigSources = map[string]string{
	"app":        `{"default_app":"index","default_timezone":"Asia/Shanghai","with_route":true,"public_path":"public","server":{"host":"127.0.0.1","port":8000,"method_override":false},"show_error_msg":false}`,
	"database":   `{"default":"mysql","auto_timestamp":true,"connections":{"mysql":{"type":"mysql","hostname":"127.0.0.1","hostport":"3306","database":"","username":"root","password":"","charset":"utf8mb4","fields_cache":false}}}`,
	"cache":      `{"default":"file","stores":{"file":{"type":"File","path":"","prefix":"","expire":0,"tag_prefix":"tag:"}}}`,
	"session":    `{"name":"THINKGOSESSID","type":"file","expire":1440,"prefix":""}`,
	"log":        `{"default":"file","channels":{"file":{"type":"File","path":"","max_files":30,"json":false,"realtime_write":false}}}`,
	"view":       `{"type":"Think","view_dir_name":"view","view_suffix":"html","tpl_begin":"{","tpl_end":"}"}`,
	"lang":       `{"default_lang":"zh-cn","auto_detect_browser":true,"allow_lang_list":[],"detect_var":"lang","use_cookie":true,"cookie_var":"think_lang","header_var":"think-lang"}`,
	"route":      `{"url_route_must":true,"default_route_pattern":"[\\w\\.]+","default_controller":"Index","default_action":"index","url_html_suffix":"html","controller_layer":"controller"}`,
	"filesystem": `{"default":"local","disks":{"local":{"type":"local","root":"./runtime/storage"},"public":{"type":"local","root":"./public/storage","url":"/storage","visibility":"public"}}}`,
	"middleware": `{"alias":{},"priority":[]}`,
	"console":    `{"commands":[]}`,
	"cookie":     `{"expire":0,"path":"/","domain":"","secure":false,"httponly":true,"samesite":"lax"}`,
	"trace":      `{"type":"Html"}`,

	"security_headers": `{"baseline":true}`,
}
