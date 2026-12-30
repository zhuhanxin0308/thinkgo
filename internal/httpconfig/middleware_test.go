package httpconfig

import (
	"errors"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/config"
	"github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
)

func middlewareErrors(cfg *config.Config, pipeline *middleware.Pipeline) error {
	var failures []error
	ApplyMiddleware(cfg.GetMap("middleware"), pipeline, func(err error) { failures = append(failures, err) })
	return errors.Join(failures...)
}

// TestMiddlewareConfigAppliesAliasesAndPriorityTypes 验证 JSON 数组和代码配置数组都能驱动中间件别名与优先级。
func TestMiddlewareConfigAppliesAliasesAndPriorityTypes(t *testing.T) {
	cfg, pipeline := config.NewConfig(), middleware.NewPipeline()
	base := middleware.Handler(func(req *context.Request, next func(*context.Request) *context.Response) *context.Response {
		return next(req)
	})
	pipeline.Alias("base", base)
	cfg.Set("middleware.alias", map[string]interface{}{"public": "base"})
	cfg.Set("middleware.priority", []string{"public"})

	configErr := middlewareErrors(cfg, pipeline)
	if pipeline.ResolveAlias("public") == nil {
		t.Fatal("middleware.alias 未解析已注册别名")
	}
	if startupErr := configErr; startupErr != nil {
		t.Fatalf("合法中间件配置不应产生启动错误: %v", startupErr)
	}
}

func TestMiddlewareAliasReportsInvalidTargetTypeBeforeValue(t *testing.T) {
	for _, tc := range []struct {
		value interface{}
		want  string
	}{
		{true, `middleware.alias["public"] 必须是已注册别名字符串`},
		{12, `middleware.alias["public"] 必须是已注册别名字符串`},
		{nil, `middleware.alias["public"] 必须是已注册别名字符串`},
		{" ", "包含空别名或空目标"},
		{"unknown", "未注册或存在循环引用"},
	} {
		cfg, pipeline := config.NewConfig(), middleware.NewPipeline()
		if err := cfg.Set("middleware.alias", map[string]interface{}{"public": tc.value}); err != nil {
			t.Fatal(err)
		}
		configErr := middlewareErrors(cfg, pipeline)
		if err := configErr; err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("别名目标 %T 应报告 %q，实际为 %v", tc.value, tc.want, err)
		}
		if pipeline.ResolveAlias("public") != nil {
			t.Fatal("非法目标不应注册别名")
		}
	}
}

// TestMiddlewareAliasesRejectNormalizedCollisions 验证冲突在发布任何别名前被确定地拒绝。
func TestMiddlewareAliasesRejectNormalizedCollisions(t *testing.T) {
	for _, target := range []string{"first", "second"} {
		t.Run(target, func(t *testing.T) {
			pipeline := middleware.NewPipeline()
			pipeline.Alias("first", func(request *context.Request, next func(*context.Request) *context.Response) *context.Response {
				return next(request)
			})
			pipeline.Alias("second", func(request *context.Request, next func(*context.Request) *context.Response) *context.Response {
				return next(request)
			})
			cfg := config.NewConfig()
			if err := cfg.Set("middleware.alias", map[string]interface{}{
				"gate": "first", " gate ": target, "other": "second",
			}); err != nil {
				t.Fatal(err)
			}
			configErr := middlewareErrors(cfg, pipeline)
			err := configErr
			if err == nil || !strings.Contains(err.Error(), "重复别名") || !strings.Contains(err.Error(), "gate") {
				t.Fatalf("规范化冲突必须产生明确启动错误: %v", err)
			}
			if pipeline.ResolveAlias("gate") != nil || pipeline.ResolveAlias("other") != nil {
				t.Fatal("冲突配置不得部分发布别名")
			}
			if pipeline.ResolveAlias("first") == nil || pipeline.ResolveAlias("second") == nil {
				t.Fatal("冲突不得破坏已注册处理器")
			}
		})
	}
}

// TestMiddlewareAliasesPreserveNormalizedChains 验证无歧义别名链与优先级继续使用规范名称。
func TestMiddlewareAliasesPreserveNormalizedChains(t *testing.T) {
	pipeline := middleware.NewPipeline()
	pipeline.Alias("base", func(request *context.Request, next func(*context.Request) *context.Response) *context.Response {
		return next(request)
	})
	cfg := config.NewConfig()
	if err := cfg.Set("middleware", map[string]interface{}{
		"alias":    map[string]interface{}{" first ": " second ", " second ": "base"},
		"priority": []string{"first", "second"},
	}); err != nil {
		t.Fatal(err)
	}
	configErr := middlewareErrors(cfg, pipeline)
	if err := configErr; err != nil {
		t.Fatal(err)
	}
	if pipeline.ResolveAlias("first") == nil || pipeline.ResolveAlias("second") == nil {
		t.Fatal("规范化别名链未完整发布")
	}
}

func TestMiddlewareRejectsAmbiguousPriorityAndUnknownFields(t *testing.T) {
	for _, tc := range []struct {
		values map[string]any
		want   string
	}{
		{map[string]any{"other": true}, "未知字段"},
		{map[string]any{"alias": true}, "必须是对象"},
		{map[string]any{"alias": map[string]any{"bad\nkey": "base"}}, "控制字符"},
		{map[string]any{"priority": "base"}, "必须是字符串数组"},
		{map[string]any{"priority": []any{1}}, "非空字符串"},
		{map[string]any{"priority": []any{"base", "base"}}, "重复别名"},
		{map[string]any{"priority": []any{"missing"}}, "未注册别名"},
	} {
		pipeline := middleware.NewPipeline()
		pipeline.Alias("base", func(req *context.Request, next func(*context.Request) *context.Response) *context.Response {
			return next(req)
		})
		var failures []error
		ApplyMiddleware(tc.values, pipeline, func(err error) { failures = append(failures, err) })
		if len(failures) != 1 || !strings.Contains(failures[0].Error(), tc.want) {
			t.Errorf("配置 %v 应报告 %q，实际 %v", tc.values, tc.want, failures)
		}
	}
}
