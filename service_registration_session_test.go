package framework

import (
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

type sessionTestService[T any] struct {
	Service
	register, initialize func(*ServiceRegistration) error
	closeCount           int
}

func (s *sessionTestService[T]) Register(r *ServiceRegistration) error {
	if s.register != nil {
		return s.register(r)
	}
	return nil
}
func (s *sessionTestService[T]) Initialize(r *ServiceRegistration) error {
	if s.initialize != nil {
		return s.initialize(r)
	}
	return nil
}
func (s *sessionTestService[T]) Shutdown() { s.closeCount++ }

func TestServiceRegistrationNestedDependenciesAndSelectiveRollback(t *testing.T) {
	app := newStagedServiceTestApp(t)
	if err := app.Initialize(); err != nil {
		t.Fatal(err)
	}
	old := &sessionTestService[int]{}
	old.register = func(r *ServiceRegistration) error { return r.Instance("billing", old) }
	if err := app.Register(old); err != nil {
		t.Fatal(err)
	}
	entered, proceed := make(chan struct{}), make(chan struct{})
	want := errors.New("invalid settings")
	nested := &sessionTestService[string]{register: func(r *ServiceRegistration) error { return r.Instance("feature", true) }}
	next := &sessionTestService[int]{}
	var ended ServiceRegistration
	next.register = func(r *ServiceRegistration) error {
		ended = *r
		if err := r.Instance("billing", next); err != nil {
			return err
		}
		return r.Instance("unrelated", "unpublished")
	}
	next.initialize = func(r *ServiceRegistration) error {
		if err := r.Register(nested); err != nil {
			return err
		}
		close(entered)
		<-proceed
		return want
	}
	result := make(chan error, 1)
	go func() { result <- app.Register(next, true) }()
	select {
	case <-entered:
	case err := <-result:
		t.Fatalf("registration failed before nested completion: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("nested registration stalled")
	}
	if app.GetService(next) != old || app.Get("billing") != old || app.GetService(nested) != nested || app.Get("feature") != true {
		t.Error("published wrong candidate or withheld independently committed dependency")
	}
	if err := ended.Instance("leaked", true); !errors.Is(err, ErrServiceRegistrationSessionClosed) {
		t.Error(err)
	}
	if err := app.Instance("unrelated", "other writer"); err != nil {
		t.Error(err)
	}
	close(proceed)
	if err := <-result; !errors.Is(err, want) {
		t.Fatal(err)
	}
	if app.GetService(next) != old || app.Get("billing") != old || app.Get("unrelated") != "other writer" || next.closeCount != 1 || old.closeCount != 0 {
		t.Fatal("failed candidate escaped or unrelated writes lost")
	}
	if err := app.BootProviders(); err != nil {
		t.Fatal(err)
	}
}

func TestServiceRegistrationPublishesFactoriesOnlyOnCommit(t *testing.T) {
	app := newStagedServiceTestApp(t)
	if err := app.Initialize(); err != nil {
		t.Fatal(err)
	}
	if err := app.Instance("scoped", "old"); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	provider := &sessionTestService[int]{register: func(r *ServiceRegistration) error {
		if err := r.BindScoped("scoped", func() int32 { return calls.Add(1) }); err != nil {
			return err
		}
		return r.Bind("copy", func(c *Container) (any, error) { return c.Make("scoped") })
	}, initialize: func(r *ServiceRegistration) error {
		if app.Get("scoped") != "old" || calls.Load() != 0 {
			t.Fatal("uncommitted factory should not resolve against root")
		}
		return nil
	}}
	scope, err := app.NewScope()
	if err != nil {
		t.Fatal(err)
	}
	defer scope.Close()
	if err = app.Register(provider); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		v, err := scope.Make("scoped")
		if err != nil || v != int32(1) {
			t.Fatalf("scope did not reuse committed factory: %v %v", v, err)
		}
	}
	if _, err := scope.Make("copy"); !errors.Is(err, ErrScopedDependencyCaptured) {
		t.Fatalf("scope lifetime check bypassed: %v", err)
	}
}

type legacySessionMix struct{ called bool }

func (s *legacySessionMix) Register()                           { s.called = true }
func (*legacySessionMix) Initialize(*ServiceRegistration) error { return nil }

type oldInitializerProvider struct{ registered bool }

func (p *oldInitializerProvider) Register(*App) error { p.registered = true; return nil }
func (*oldInitializerProvider) Boot(*App) error       { return nil }
func (*oldInitializerProvider) Initialize(*App) error { return nil }

type nativeSessionProvider struct{ child *sessionTestService[bool] }

func (*nativeSessionProvider) Register(*App) error                       { return nil }
func (*nativeSessionProvider) Boot(*App) error                           { return nil }
func (p *nativeSessionProvider) Initialize(s *ServiceRegistration) error { return s.Register(p.child) }

func TestLateNativeProviderAndMixedSignatures(t *testing.T) {
	app := newStagedServiceTestApp(t)
	if err := app.Initialize(); err != nil {
		t.Fatal(err)
	}
	mix := &legacySessionMix{}
	if err := app.Register(mix); !errors.Is(err, ErrServiceRegistrationSessionRequired) || mix.called {
		t.Fatal("mixed signature allowed a legacy root mutation", err)
	}
	legacy := &oldInitializerProvider{}
	if err := app.RegisterProvider(legacy); !errors.Is(err, ErrServiceRegistrationSessionRequired) || legacy.registered {
		t.Fatal("legacy late provider must fail before Register", err)
	}
	child := &sessionTestService[bool]{}
	done := make(chan error, 1)
	go func() { done <- app.RegisterProvider(&nativeSessionProvider{child}) }()
	select {
	case err := <-done:
		if err != nil || app.GetService(child) != child {
			t.Fatal("missing child", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("native Initialize reentered phase lock")
	}
}

func TestLateCandidateExitDoesNotPublishBindings(t *testing.T) {
	app := newStagedServiceTestApp(t)
	if err := app.Initialize(); err != nil {
		t.Fatal(err)
	}
	old := &sessionTestService[int]{register: func(r *ServiceRegistration) error { return r.Instance("billing", "old") }}
	if err := app.Register(old); err != nil {
		t.Fatal(err)
	}
	next := &sessionTestService[int]{register: func(r *ServiceRegistration) error { return r.Instance("billing", "new") }, initialize: func(*ServiceRegistration) error { runtime.Goexit(); return nil }}
	done := make(chan struct{})
	go func() { defer close(done); _ = app.Register(next, true); t.Error("Goexit must unwind original caller") }()
	<-done
	if app.Get("billing") != "old" || app.GetService(next) != old || next.closeCount != 1 || app.StartupError() != nil {
		t.Fatal("Goexit replacement corrupted live service")
	}
}

func TestBootWaitsForAdmittedSessionDependency(t *testing.T) {
	app := newStagedServiceTestApp(t)
	if err := app.Initialize(); err != nil {
		t.Fatal(err)
	}
	entered, proceed := make(chan struct{}), make(chan struct{})
	child := &sessionTestService[string]{}
	outer := &sessionTestService[int]{initialize: func(s *ServiceRegistration) error {
		close(entered)
		<-proceed
		return s.Register(child)
	}}
	reg, boot := make(chan error, 1), make(chan error, 1)
	go func() { reg <- app.Register(outer) }()
	<-entered
	go func() { boot <- app.BootProviders() }()
	waitForServiceRegistrationPhase(t, app, func(l *providerLifecycle) bool { return l.booting })
	if err := app.Register(&sessionTestService[bool]{}); !errors.Is(err, ErrProviderRegistrationClosed) {
		t.Error("unrelated new registration crossed boot", err)
	}
	close(proceed)
	if err := <-reg; err != nil {
		t.Fatal("admitted dependency refused", err)
	}
	if err := <-boot; err != nil || app.GetService(child) != child {
		t.Fatal("boot lost registered child", err)
	}
}

func TestOwnedCandidateShutsDownWhenApplicationClosesBeforePublish(t *testing.T) {
	for _, replace := range []bool{false, true} {
		label := "first"
		if replace {
			label = "replacement"
		}
		t.Run(label, func(t *testing.T) {
			app := newStagedServiceTestApp(t)
			old := &sessionTestService[int]{}
			if replace {
				old.register = func(session *ServiceRegistration) error { return session.Instance("ticket", "old") }
				if err := app.Register(old); err != nil {
					t.Fatal(err)
				}
			}
			registered, release := make(chan struct{}), make(chan struct{})
			candidate := &sessionTestService[int]{register: func(session *ServiceRegistration) error {
				if err := session.Instance("ticket", "candidate"); err != nil {
					return err
				}
				close(registered)
				<-release
				return nil
			}}
			regResult, closeResult := make(chan error, 1), make(chan error, 1)
			go func() { regResult <- app.Register(candidate, replace) }()
			<-registered
			go func() { closeResult <- app.Close() }()
			waitForServiceRegistrationPhase(t, app, func(l *providerLifecycle) bool { return l.closing })
			close(release)
			if err := <-regResult; !errors.Is(err, ErrApplicationClosed) {
				t.Fatal("candidate unexpectedly committed", err)
			}
			if err := <-closeResult; err != nil {
				t.Fatal(err)
			}
			if candidate.closeCount != 1 {
				t.Fatalf("discarded registered candidate closed %d times", candidate.closeCount)
			}
			if replace && (app.GetService(old) != old || old.closeCount != 1) {
				t.Fatal("closure lost or double-shut old service")
			}
			if value, exists := app.container.LookupInstance("ticket"); (replace && (value != "old" || !exists)) || (!replace && exists) {
				t.Fatal("aborted candidate binding visible")
			}
		})
	}
}
