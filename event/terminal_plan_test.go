package event

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// 计划在注册锁之外消费独占列表，注销和重入注册都只能影响后续计划。
func TestTerminalPlanRetainsCapturedListeners(t *testing.T) {
	dispatcher := NewDispatcher()
	var order []string
	if err := dispatcher.ListenPriority("framework.*End", &SimpleListener{Handler: func(Event) error {
		order = append(order, "通配优先")
		return dispatcher.Listen("next", &SimpleListener{})
	}}, 1); err != nil {
		t.Fatal(err)
	}
	handle, err := dispatcher.ListenWithHandle(EventHttpEnd, &SimpleListener{Handler: func(Event) error {
		order = append(order, "精确匹配")
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := dispatcher.PlanTerminal(EventHttpEnd)
	if err != nil || !plan.HasListeners() {
		t.Fatalf("无法捕获已注册的监听器：%v", err)
	}
	if err := handle.Remove(); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.Remove("framework.*End"); err != nil {
		t.Fatal(err)
	}
	current, err := dispatcher.PlanTerminal(EventHttpEnd)
	if err != nil || current.HasListeners() {
		t.Fatalf("注销没有在下一次计划生效：%v", err)
	}
	if err := plan.DispatchSerialContext(t.Context(), NewEvent(EventHttpEnd, nil)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(order, []string{"通配优先", "精确匹配"}) || !dispatcher.HasListeners("next") {
		t.Fatalf("捕获顺序、注销隔离或重入注册有误：%v", order)
	}
	if err := current.DispatchSerialContext(t.Context(), NewEvent(EventHttpEnd, nil)); err != nil {
		t.Fatal(err)
	}
	if len(order) != 2 {
		t.Fatalf("空计划意外重复执行旧监听器：%v", order)
	}
}

func TestTerminalPlanValidatesItsEventBoundary(t *testing.T) {
	dispatcher := NewDispatcher()
	plan, err := dispatcher.PlanTerminal(EventHttpEnd)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name string
		ctx  context.Context
		evt  Event
		want error
	}{
		{name: "空上下文", evt: NewEvent(EventHttpEnd, nil), want: ErrInvalidEventContext},
		{name: "空事件", ctx: t.Context(), want: ErrInvalidEvent},
		{name: "类型化空事件", ctx: t.Context(), evt: (*SimpleEvent)(nil), want: ErrInvalidEvent},
		{name: "另一个事件", ctx: t.Context(), evt: NewEvent(EventHttpRun, nil), want: ErrInvalidEvent},
		{name: "非法名称", ctx: t.Context(), evt: NewEvent("invalid*", nil), want: ErrInvalidEventName},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := plan.DispatchSerialContext(test.ctx, test.evt); !errors.Is(err, test.want) {
				t.Fatalf("事件边界错误：got=%v want=%v", err, test.want)
			}
		})
	}
	if _, err := dispatcher.PlanTerminal("invalid*"); !errors.Is(err, ErrInvalidEventName) {
		t.Fatalf("计划接受了非法名称：%v", err)
	}
	if _, err := (*Dispatcher)(nil).PlanTerminal(EventHttpEnd); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("空调度器错误：%v", err)
	}
	var empty TerminalPlan
	if empty.HasListeners() || empty.DispatchSerialContext(t.Context(), NewEvent(EventHttpEnd, nil)) != nil {
		t.Fatal("零值计划必须是有效的空计划")
	}
}
