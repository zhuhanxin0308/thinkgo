package framework_test

import (
	"errors"
	"sync"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
)

func TestCopiedRunLeaseCannotReleaseAnotherHost(t *testing.T) {
	app := &framework.App{}
	first, err := app.AcquireRunLease()
	if err != nil {
		t.Fatal(err)
	}
	second, err := app.AcquireRunLease()
	if err != nil {
		t.Fatal(err)
	}
	copyOfFirst := *first
	var wg sync.WaitGroup
	wg.Go(first.Release)
	wg.Go(copyOfFirst.Release)
	wg.Wait()
	if err := app.Close(); !errors.Is(err, framework.ErrApplicationRunning) {
		t.Fatalf("second host lost lease: %v", err)
	}
	second.Release()
	if err := app.Close(); err != nil {
		t.Fatal(err)
	}
	var empty framework.RunLease
	empty.Release()
	(*framework.RunLease)(nil).Release()
}
