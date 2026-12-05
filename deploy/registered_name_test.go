package deploy

import (
	"context"
	"testing"

	framework "github.com/zhuhanxin0308/thinkgo/v3"
)

type relabeledCheck struct {
	name  string
	reads int
}

func (c *relabeledCheck) Name() string { c.reads++; return c.name }
func (c *relabeledCheck) Run(context.Context, *framework.App) Result {
	return Result{Name: c.name, Level: LevelPass}
}

func TestAuditorUsesRegisteredName(t *testing.T) {
	a, z := &relabeledCheck{name: "a"}, &relabeledCheck{name: "z"}
	auditor, err := NewAuditor(z, a)
	if err != nil {
		t.Fatal(err)
	}
	// The plugin can be reconfigured after registration; that must not
	// change the order or identity exposed by this already-created auditor.
	a.name, z.name = "renamed", "renamed"
	for _, canceled := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		if canceled {
			cancel()
		}
		report := auditor.Run(ctx, nil)
		cancel()
		level := LevelPass
		if canceled {
			level = LevelFail
		}
		if len(report.Results) != 2 || report.Results[0].Name != "a" || report.Results[1].Name != "z" || report.Results[0].Level != level || report.Results[1].Level != level {
			t.Fatalf("canceled=%v: %#v", canceled, report.Results)
		}
	}
	if a.reads != 1 || z.reads != 1 {
		t.Fatalf("looked up names %d/%d times; want once per registration", a.reads, z.reads)
	}
	// A new auditor observes current names and rejects the now-duplicate keys.
	if _, err := NewAuditor(a, z); err == nil {
		t.Fatal("accepted duplicate registered names")
	}
}
