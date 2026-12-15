package event

import (
	"errors"
	"os"
	"testing"
)

type panickingEvent struct{}

type nilPanicEvent struct{}

func (nilPanicEvent) Name() string { panic(nil) }

func TestDispatcherIsolatesLegacyNilPanic(t *testing.T) {
	t.Setenv("GODEBUG", os.Getenv("GODEBUG")+",panicnil=1")
	dispatcher := NewDispatcher()
	register := func(staged *Dispatcher) error {
		if err := staged.Listen("staged", &SimpleListener{}); err != nil {
			return err
		}
		panic(nil)
	}
	for _, err := range []error{
		dispatcher.RegisterTransaction(register),
		dispatcher.Subscribe(issue33Subscriber(register)),
		dispatcher.Dispatch(nilPanicEvent{}),
	} {
		if !errors.Is(err, ErrEventCallbackPanic) || dispatcher.HasListener("staged") {
			t.Fatalf("注册或事件回调的异常未隔离：%v", err)
		}
	}
	if err := dispatcher.Bind(map[string]Factory{"alias": func(data any) Event {
		if data != nil {
			panic(nil)
		}
		return NewEvent("bound", nil)
	}}); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.Trigger("alias", "value"); !errors.Is(err, ErrEventCallbackPanic) {
		t.Fatalf("工厂异常分类错误：%v", err)
	}
	var calls int
	if err := dispatcher.Listen("test", &SimpleListener{Handler: func(Event) error { panic(nil) }}); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.Listen("test", &SimpleListener{Handler: func(Event) error { calls++; return nil }}); err != nil {
		t.Fatal(err)
	}
	if err := dispatcher.Dispatch(NewEvent("test", nil)); !errors.Is(err, ErrEventCallbackPanic) || calls != 0 {
		t.Fatalf("普通分发应在异常时停下：错误=%v，后续次数=%d", err, calls)
	}
	if err := dispatcher.DispatchTerminalContext(t.Context(), NewEvent("test", nil)); !errors.Is(err, ErrEventCallbackPanic) || calls != 1 {
		t.Fatalf("终止分发应记录异常并继续：错误=%v，后续次数=%d", err, calls)
	}
}

func (panickingEvent) Name() string { panic("event name panic") }

type panickingSubscriber struct{}

func (*panickingSubscriber) Subscribe(dispatcher *Dispatcher) error { panic("subscriber panic") }

// TestDispatcherZeroValueAndInvalidInputs 验证零值可用且 nil、空名称、畸形通配符会被拒绝。
func TestDispatcherZeroValueAndInvalidInputs(t *testing.T) {
	var dispatcher Dispatcher
	listener := &SimpleListener{}
	if err := dispatcher.Listen("user.created", listener); err != nil {
		t.Fatalf("Dispatcher 零值注册失败: %v", err)
	}
	if err := dispatcher.Dispatch(NewEvent("user.created", nil)); err != nil {
		t.Fatalf("Dispatcher 零值分发失败: %v", err)
	}

	var nilListener *SimpleListener
	if err := dispatcher.Listen("user.created", nilListener); !errors.Is(err, ErrInvalidListener) {
		t.Fatalf("类型化 nil 监听器应返回 ErrInvalidListener，实际为 %v", err)
	}
	if err := dispatcher.Listen("", listener); !errors.Is(err, ErrInvalidEventName) {
		t.Fatalf("空事件名应返回 ErrInvalidEventName，实际为 %v", err)
	}
	if err := dispatcher.Listen("user.[", listener); !errors.Is(err, ErrInvalidEventName) {
		t.Fatalf("畸形通配符应返回 ErrInvalidEventName，实际为 %v", err)
	}
	if err := dispatcher.Listen("user.created", listener, true, false); !errors.Is(err, ErrInvalidListener) {
		t.Fatalf("多个首位参数应返回 ErrInvalidListener，实际为 %v", err)
	}
	if err := dispatcher.Dispatch(nil); !errors.Is(err, ErrInvalidEvent) {
		t.Fatalf("nil 事件应返回 ErrInvalidEvent，实际为 %v", err)
	}
}

// TestDispatcherConvertsCallbackPanicsToErrors 验证事件、监听器和订阅者 panic 不会击穿应用进程。
func TestDispatcherConvertsCallbackPanicsToErrors(t *testing.T) {
	dispatcher := NewDispatcher()
	if err := dispatcher.Listen("panic", &SimpleListener{Handler: func(Event) error { panic("listener panic") }}); err != nil {
		t.Fatalf("注册 panic 监听器失败: %v", err)
	}
	if err := dispatcher.Dispatch(NewEvent("panic", nil)); !errors.Is(err, ErrEventCallbackPanic) {
		t.Fatalf("监听器 panic 应返回 ErrEventCallbackPanic，实际为 %v", err)
	}
	if err := dispatcher.Dispatch(panickingEvent{}); !errors.Is(err, ErrEventCallbackPanic) {
		t.Fatalf("事件 Name panic 应返回 ErrEventCallbackPanic，实际为 %v", err)
	}
	if err := dispatcher.Subscribe(&panickingSubscriber{}); !errors.Is(err, ErrEventCallbackPanic) {
		t.Fatalf("订阅者 panic 应返回 ErrEventCallbackPanic，实际为 %v", err)
	}
	listenerErr := errors.New("listener failed")
	errorDispatcher := NewDispatcher()
	if err := errorDispatcher.Listen("failed", &SimpleListener{Handler: func(Event) error { return listenerErr }}); err != nil {
		t.Fatalf("注册失败监听器失败: %v", err)
	}
	if err := errorDispatcher.Dispatch(NewEvent("failed", nil)); !errors.Is(err, listenerErr) {
		t.Fatalf("监听器返回错误应传播给调用方，实际为 %v", err)
	}
}

// TestDispatcherForgetRemovesExactAndWildcardListeners 验证动态监听器可释放，避免长期进程持续累积。
func TestDispatcherForgetRemovesExactAndWildcardListeners(t *testing.T) {
	dispatcher := NewDispatcher()
	called := 0
	listener := &SimpleListener{Handler: func(Event) error {
		called++
		return nil
	}}
	if err := dispatcher.Listen("user.created", listener); err != nil {
		t.Fatalf("注册精确监听器失败: %v", err)
	}
	if err := dispatcher.Listen("user.*", listener); err != nil {
		t.Fatalf("注册通配监听器失败: %v", err)
	}
	if err := dispatcher.Forget("user.created"); err != nil {
		t.Fatalf("移除精确监听器失败: %v", err)
	}
	if err := dispatcher.Forget("user.*"); err != nil {
		t.Fatalf("移除通配监听器失败: %v", err)
	}
	if err := dispatcher.Dispatch(NewEvent("user.created", nil)); err != nil {
		t.Fatalf("分发清理后的事件失败: %v", err)
	}
	if called != 0 {
		t.Fatalf("已移除监听器不应执行，实际调用 %d 次", called)
	}
}

type propagationProbe struct {
	Event
	stopped func() bool
}

func (p propagationProbe) IsPropagationStopped() bool { return p.stopped() }

// TestPropagationCallbackBoundary 停止传播检查与监听器遵循相同的异常返回约定。
func TestPropagationCallbackBoundary(t *testing.T) {
	for _, tc := range []struct {
		name  string
		probe func() bool
		calls int
		want  error
	}{
		{"continue", func() bool { return false }, 2, nil},
		{"stop", func() bool { return true }, 1, nil},
		{"panic", func() bool { panic("传播检查失败") }, 1, ErrEventCallbackPanic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewDispatcher()
			calls := 0
			const name = "invoice.sent"
			for range 2 {
				if err := d.Listen(name, &SimpleListener{Handler: func(Event) error { calls++; return nil }}); err != nil {
					t.Fatal(err)
				}
			}
			err := d.Dispatch(propagationProbe{NewEvent(name, nil), tc.probe})
			if !errors.Is(err, tc.want) || calls != tc.calls {
				t.Fatalf("调用 %d 次，返回 %v", calls, err)
			}
		})
	}
}
