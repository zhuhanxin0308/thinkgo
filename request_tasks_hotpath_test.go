package framework_test

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
)

// 通过公开租约和关闭入口验证两批任务、多种重复预算以及业务与运维任务混合排空。
func TestRequestTaskCloseKeepsExactMixedBudget(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release []int
		want    time.Duration
	}{
		{"primary-only", []int{1, 2, 3, 4}, 9 * time.Millisecond},
		{"released-primary", []int{0, 2, 3}, 7 * time.Millisecond},
		{"other-overflow", []int{0, 1, 4}, 4 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				app := &framework.App{}
				prior, err := app.AcquireOperationalRequestTask(time.Hour)
				if err != nil {
					t.Fatal(err)
				}
				prior.Release()
				var leases []*framework.RequestTask
				for i, timeout := range []time.Duration{9, 7, 4, 4, 7} {
					var lease *framework.RequestTask
					if i%2 == 0 {
						lease, err = app.AcquireRequestTask(5, timeout*time.Millisecond)
					} else {
						lease, err = app.AcquireOperationalRequestTask(timeout * time.Millisecond)
					}
					if err != nil {
						t.Fatal(err)
					}
					leases = append(leases, lease)
				}
				for _, i := range tc.release {
					leases[i].Release()
				}
				start := time.Now()
				err = app.Close()
				if !errors.Is(err, framework.ErrRequestTasksPending) || time.Since(start) != tc.want {
					t.Fatalf("Close: elapsed %v, error %v; want %v and pending", time.Since(start), err, tc.want)
				}
				for _, lease := range leases {
					lease.Release()
				}
				if err := app.Close(); err != nil {
					t.Fatal(err)
				}
				got := app.RequestTaskSnapshot()
				if got.Active != 0 || got.Operational != 0 || got.Completed != 6 || got.ShutdownTimeouts != 1 {
					t.Fatalf("final snapshot: %+v", got)
				}
			})
		})
	}
}

func BenchmarkRequestTaskAdmissionRelease(b *testing.B) {
	for _, tc := range []struct {
		name  string
		mixed bool
	}{{"single-budget", false}, {"mixed-budgets", true}} {
		b.Run(tc.name, func(b *testing.B) {
			app := &framework.App{}
			// 保留首个在途任务；混合场景下其他业务任务使用不同的预算。
			base, err := app.AcquireOperationalRequestTask(time.Second)
			if err != nil {
				b.Fatal(err)
			}
			defer base.Release()
			timeout := time.Second
			if tc.mixed {
				timeout *= 2
			}
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					lease, err := app.AcquireRequestTask(1<<20, timeout)
					if err != nil {
						b.Error(err)
						return
					}
					lease.Release()
				}
			})
		})
	}
}
