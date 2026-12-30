package framework_test

import (
	"errors"
	"reflect"
	"strconv"
	"sync"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
)

type invoiceReader interface{ Number() string }
type invoiceStore struct{ number string }

func (s *invoiceStore) Number() string { return s.number }

// 同一个名称反复替换时，实例、工厂与显式接口声明必须同步更换索引。
func TestServiceTypeIndexTracksMutation(t *testing.T) {
	app := framework.NewAppUninitialized(t.TempDir())
	defer app.Close()
	storeType := reflect.TypeFor[*invoiceStore]()
	readerType := reflect.TypeFor[invoiceReader]()
	check := func(target reflect.Type, name string, want error) {
		t.Helper()
		got, err := app.ServiceNameForType(target)
		if got != name || !errors.Is(err, want) {
			t.Fatalf("查找 %v 得到 %q, %v，期待 %q, %v", target, got, err, name, want)
		}
	}
	const key = "billing.current"
	if err := app.Instance(key, &invoiceStore{}); err != nil {
		t.Fatal(err)
	}
	check(storeType, key, nil)
	check(readerType, "", framework.ErrServiceNotBound)
	typed, err := framework.NewTypedServiceKey[invoiceReader](key)
	if err != nil {
		t.Fatal(err)
	}
	if err := framework.InstanceTyped[invoiceReader](app, typed, &invoiceStore{}); err != nil {
		t.Fatal(err)
	}
	check(storeType, "", framework.ErrServiceNotBound)
	check(readerType, key, nil)
	if err := app.BindFactory(key, reflect.TypeFor[invoiceStore]()); err != nil {
		t.Fatal(err)
	}
	check(storeType, key, nil)
	check(readerType, "", framework.ErrServiceNotBound)
	if err := app.Bind(key, func() any { return &invoiceStore{} }); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Make(key); err != nil {
		t.Fatal(err)
	}
	check(storeType, "", framework.ErrServiceNotBound)
	check(reflect.TypeFor[any](), "", framework.ErrServiceNotBound)
	if err := app.Bind(key, &invoiceStore{}); err != nil {
		t.Fatal(err)
	}
	check(storeType, key, nil)
	if err := app.BindFactory(key, func() (*invoiceStore, bool) { return nil, false }); err != nil {
		t.Fatal(err)
	}
	check(storeType, "", framework.ErrServiceNotBound)
	if _, err := app.Make(key); !errors.Is(err, framework.ErrServiceUnavailable) {
		t.Fatalf("缺少合法返回签名的工厂应保留显式解析错误：%v", err)
	}
	if err := app.BindFactory(key, func() *invoiceStore { return &invoiceStore{} }); err != nil {
		t.Fatal(err)
	}
	check(storeType, key, nil)
	if err := app.Delete(key); err != nil {
		t.Fatal(err)
	}
	check(storeType, "", framework.ErrServiceNotBound)
}

// 注册会话内尚未提交的类型不能覆盖应用的现有索引。
type stagedInvoiceService struct {
	app  *framework.App
	fail error
}

func (s *stagedInvoiceService) Register(registration *framework.ServiceRegistration) error {
	if err := registration.Instance("billing", &invoiceStore{}); err != nil {
		return err
	}
	if err := registration.Bind("billing", func() invoiceReader { return &invoiceStore{} }); err != nil {
		return err
	}
	if _, err := s.app.ServiceNameForType(reflect.TypeFor[invoiceReader]()); !errors.Is(err, framework.ErrServiceNotBound) {
		return errors.New("服务提交前已暴露新类型")
	}
	return s.fail
}

func TestServiceTypeIndexOnlyPublishesCommittedBindings(t *testing.T) {
	for _, failure := range []error{nil, errors.New("拒绝变更")} {
		app := framework.NewAppUninitialized(t.TempDir())
		t.Cleanup(func() { _ = app.Close() })
		if err := app.Instance("billing", &invoiceStore{}); err != nil {
			t.Fatal(err)
		}
		if err := app.Register(&stagedInvoiceService{app, failure}); !errors.Is(err, failure) {
			t.Fatal(err)
		}
		current, absent := reflect.TypeFor[invoiceReader](), reflect.TypeFor[*invoiceStore]()
		if failure != nil {
			current, absent = absent, current
		}
		if name, err := app.ServiceNameForType(current); name != "billing" || err != nil {
			t.Fatalf("提交后类型与绑定不一致：%v %s %v", current, name, err)
		}
		if _, err := app.ServiceNameForType(absent); !errors.Is(err, framework.ErrServiceNotBound) {
			t.Fatalf("遗留了未发布的类型：%v %v", absent, err)
		}
	}
}

func TestServiceTypeRespectsApplicationLifecycle(t *testing.T) {
	typ := reflect.TypeFor[*invoiceStore]()
	if _, err := (*framework.App)(nil).ServiceNameForType(typ); !errors.Is(err, framework.ErrNilApplication) {
		t.Fatal(err)
	}
	app := framework.NewAppUninitialized(t.TempDir())
	if err := app.Instance("billing", &invoiceStore{}); err != nil {
		t.Fatal(err)
	}
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := app.ServiceNameForType(typ); !errors.Is(err, framework.ErrApplicationClosed) {
		t.Fatalf("应用关闭后仍可解析服务名：%v", err)
	}
}

func TestServiceTypeTypedRegistrationFailures(t *testing.T) {
	key, err := framework.NewTypedServiceKey[invoiceReader]("billing")
	if err != nil {
		t.Fatal(err)
	}
	factory := func(*framework.Container) (invoiceReader, error) { return &invoiceStore{}, nil }
	for _, test := range []struct {
		app  *framework.App
		want error
	}{{nil, framework.ErrNilApplication}, {&framework.App{}, framework.ErrServiceUnavailable}} {
		if err := framework.InstanceTyped[invoiceReader](test.app, key, &invoiceStore{}); !errors.Is(err, test.want) {
			t.Fatalf("无法使用的应用接受了实例：%v", err)
		}
		if err := framework.BindTyped(test.app, key, factory); !errors.Is(err, test.want) {
			t.Fatalf("无法使用的应用接受了工厂：%v", err)
		}
	}
	app := framework.NewAppUninitialized(t.TempDir())
	defer app.Close()
	if err := app.Instance(key.Name(), &invoiceStore{}); err != nil {
		t.Fatal(err)
	}
	var unavailable *invoiceStore
	if err := framework.InstanceTyped[invoiceReader](app, key, unavailable); !errors.Is(err, framework.ErrServiceUnavailable) {
		t.Fatalf("类型化空指针不能替换有效绑定：%v", err)
	}
	if err := framework.BindTyped(app, key, nil); !errors.Is(err, framework.ErrServiceUnavailable) {
		t.Fatalf("空工厂不能替换有效绑定：%v", err)
	}
	if name, err := app.ServiceNameForType(reflect.TypeFor[*invoiceStore]()); name != key.Name() || err != nil {
		t.Fatalf("失败的注册改变了类型索引：%s %v", name, err)
	}
	cause := errors.New("账单存储不可用")
	for _, failure := range []error{cause, nil} {
		if err := framework.BindTyped(app, key, func(*framework.Container) (invoiceReader, error) {
			return unavailable, failure
		}); err != nil {
			t.Fatal(err)
		}
		if name, err := app.ServiceNameForType(reflect.TypeFor[invoiceReader]()); name != key.Name() || err != nil {
			t.Fatalf("工厂声明缺失：%s %v", name, err)
		}
		if _, err := framework.ResolveTyped(app, key); !errors.Is(err, framework.ErrServiceUnavailable) || (failure != nil && !errors.Is(err, cause)) {
			t.Fatalf("泛型工厂错误原因丢失：%v", err)
		}
	}
}

func TestServiceTypeAmbiguityDoesNotRunFactories(t *testing.T) {
	app := framework.NewAppUninitialized(t.TempDir())
	defer app.Close()
	target := reflect.TypeFor[invoiceReader]()
	builds := 0
	factory := func() invoiceReader {
		builds++
		return &invoiceStore{number: "current"}
	}
	if err := app.Bind("current", factory); err != nil {
		t.Fatal(err)
	}
	if err := app.BindScoped("archive", factory); err != nil {
		t.Fatal(err)
	}
	if _, err := app.ServiceNameForType(target); !errors.Is(err, framework.ErrAmbiguousServiceType) || builds != 0 {
		t.Fatalf("多实现不能隐式选择或执行工厂：%v，构造 %d 次", err, builds)
	}
	if current, err := app.Make("current"); err != nil || current.(invoiceReader).Number() != "current" {
		t.Fatalf("显式服务名解析失败：%v", err)
	}
	if err := app.Delete("archive"); err != nil {
		t.Fatal(err)
	}
	if name, err := app.ServiceNameForType(target); name != "current" || err != nil {
		t.Fatalf("删除后未恢复唯一声明：%s %v", name, err)
	}
}

func TestServiceTypeConcurrentRebind(t *testing.T) {
	app := framework.NewAppUninitialized(t.TempDir())
	defer app.Close()
	target := reflect.TypeFor[*invoiceStore]()
	const name = "billing"
	if err := app.Instance(name, &invoiceStore{}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	const replacements = 100
	wg.Go(func() {
		for range replacements {
			if err := app.BindScoped(name, func() *invoiceStore { return &invoiceStore{} }); err != nil {
				t.Error(err)
				return
			}
		}
	})
	for range replacements {
		if got, err := app.ServiceNameForType(target); got != name || err != nil {
			t.Fatalf("替换时丢失索引：%q %v", got, err)
		}
	}
	wg.Wait()
}

// 比较少量和大量无关绑定下的查找成本，注册和关闭不计入耗时。
func BenchmarkServiceNameForType(b *testing.B) {
	const manyServices = 10000
	for _, total := range []int{0, manyServices} {
		b.Run(strconv.Itoa(total), func(b *testing.B) {
			app := framework.NewAppUninitialized(b.TempDir())
			defer app.Close()
			for i := range total {
				if err := app.Instance(strconv.Itoa(i), i); err != nil {
					b.Fatal(err)
				}
			}
			if err := app.Instance("billing", &invoiceStore{}); err != nil {
				b.Fatal(err)
			}
			target := reflect.TypeFor[*invoiceStore]()
			b.ReportAllocs()
			for b.Loop() {
				if name, err := app.ServiceNameForType(target); name != "billing" || err != nil {
					b.Fatalf("查找失败：%q %v", name, err)
				}
			}
		})
	}
}
