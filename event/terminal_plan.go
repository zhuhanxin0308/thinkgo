package event

import (
	"context"
	"fmt"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/cleanup"
)

// TerminalPlan 保存捕获时匹配的终止监听器及其顺序。后续注册、注销不会改变本计划；
// 监听器实例本身仍由注册者管理。零值是没有监听器的有效计划。
type TerminalPlan struct {
	eventName string
	listeners []listenerEntry
}

// PlanTerminal 为实际事件名称捕获不可变监听计划，不执行监听器或事件工厂。
// 它与直接分发一样匹配精确名称和通配规则；名称使用 Event.Name 的值，不展开别名。
func (d *Dispatcher) PlanTerminal(eventName string) (TerminalPlan, error) {
	if d == nil {
		return TerminalPlan{}, fmt.Errorf("%w: 调度器不能为空", ErrInvalidEvent)
	}
	if err := validateEventName(eventName, false); err != nil {
		return TerminalPlan{}, err
	}
	return TerminalPlan{eventName: eventName, listeners: d.resolveListeners(eventName)}, nil
}

// HasListeners 报告本计划是否包含监听器，供调用者选择与实际分发一致的监督路径。
func (plan TerminalPlan) HasListeners() bool { return len(plan.listeners) != 0 }

// DispatchSerialContext 在调用协程中执行已捕获的终止监听器，继续使用既有优先级、
// 错误汇总和异常收尾规则。调用者负责等待预算，不得把计划用于其他名称的事件。
func (plan TerminalPlan) DispatchSerialContext(ctx context.Context, currentEvent Event) (err error) {
	ctx, result := cleanup.UnwrapTerminalResult(ctx)
	if result != nil {
		defer func() { *result = err }()
	}
	if ctx == nil {
		return ErrInvalidEventContext
	}
	eventName, err := terminalEventName(currentEvent)
	if err != nil {
		return err
	}
	if plan.eventName != "" && plan.eventName != eventName {
		return fmt.Errorf("%w: 终止计划属于事件 %q，不能分发 %q", ErrInvalidEvent, plan.eventName, eventName)
	}
	dispatchTerminalListeners(ctx, eventName, currentEvent, plan.listeners, &err)
	return err
}

func terminalEventName(currentEvent Event) (string, error) {
	if isNilEventValue(currentEvent) {
		return "", fmt.Errorf("%w: 事件不能为空", ErrInvalidEvent)
	}
	eventName, err := safeEventName(currentEvent)
	if err != nil {
		return "", err
	}
	if err := validateEventName(eventName, false); err != nil {
		return "", err
	}
	return eventName, nil
}
