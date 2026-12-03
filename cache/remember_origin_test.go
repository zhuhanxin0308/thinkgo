package cache

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
)

func TestRememberMissCannotCommitAcrossInvalidation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		invalidate func(*Cache) error
	}{
		{"key", func(c *Cache) error { return c.Forget("product:42") }},
		{"prefix", func(c *Cache) error { return c.ClearPrefix("product:") }},
		{"store", func(c *Cache) error { return c.Flush() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cache := NewCache(nil, driver.NewMemory())
				const key = "product:42"
				entered, unblock := make(chan struct{}), make(chan struct{})
				finished := make(chan error, 1)
				go func() {
					_, err := cache.Remember(key, time.Minute, func() (any, error) { close(entered); <-unblock; return "old", nil })
					finished <- err
				}()
				<-entered
				if err := tc.invalidate(cache); err != nil {
					t.Fatal(err)
				}
				close(unblock)
				if err := <-finished; !errors.Is(err, ErrCacheLockLost) {
					t.Errorf("old load accepted: %v", err)
				}
				if v, found, err := cache.Get(key); err != nil || found {
					t.Fatalf("stale load visible: %v %v %v", v, found, err)
				}
			})
		})
	}
}

func TestRememberAfterInvalidationUsesNewFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := NewCache(nil, driver.NewMemory())
		const key = "profile:42"
		entered, unblock := make(chan struct{}), make(chan struct{})
		first := make(chan error, 1)
		go func() {
			_, err := cache.Remember(key, time.Minute, func() (any, error) { close(entered); <-unblock; return "old", nil })
			first <- err
		}()
		<-entered
		if err := cache.Forget(key); err != nil {
			t.Fatal(err)
		}
		second := make(chan any, 1)
		go func() {
			v, err := cache.Remember(key, time.Minute, func() (any, error) { return "new", nil })
			if err != nil {
				v = err
			}
			second <- v
		}()
		synctest.Wait()
		select {
		case v := <-second:
			if v != "new" {
				t.Errorf("new load got %v", v)
			}
		default:
			t.Error("new load joined invalidated flight")
		}
		close(unblock)
		if err := <-first; !errors.Is(err, ErrCacheLockLost) {
			t.Errorf("old flight result: %v", err)
		}
		if v, found, err := cache.Get(key); err != nil || !found || v != "new" {
			t.Errorf("fresh result lost: %v %v %v", v, found, err)
		}
	})
}

type rememberInterveningFill struct {
	*driver.Memory
	target       string
	reservations int
}

func (d *rememberInterveningFill) IncContext(ctx context.Context, key string, step int64) (int64, error) {
	d.reservations++
	if d.target != "" {
		if err := d.Memory.Set(d.target, "filled", time.Minute); err != nil {
			return 0, err
		}
		d.target = ""
	}
	return d.Memory.Inc(key, step)
}

func TestRememberReusesInterveningFillAndKeepsFastHit(t *testing.T) {
	backend := &rememberInterveningFill{Memory: driver.NewMemory(), target: "product"}
	manager := NewCache(nil, backend)
	mustNotLoad := func() (any, error) { t.Fatal("unexpected callback on cache hit"); return nil, nil }
	verify := func() {
		t.Helper()
		if value, err := manager.Remember("product", time.Minute, mustNotLoad); err != nil || value != "filled" {
			t.Fatal(value, err)
		}
	}
	verify()
	if backend.reservations != 1 {
		t.Fatalf("leader reread should reuse the fill, got %d reservations", backend.reservations)
	}
	verify()
	if backend.reservations != 1 {
		t.Fatalf("initial fast hit reserved another ticket, got %d reservations", backend.reservations)
	}
}
