package framework

import (
	"os"
	"testing"
)

const projectCaptureMarker = "THINKGO_CAPTURE_MARKER"

type projectCaptureSwitch struct{}

// UnmarshalJSON 在一次真实的环境覆盖过程中改变宿主状态，复现两个捕获时刻的差别。
func (*projectCaptureSwitch) UnmarshalJSON([]byte) error {
	return os.Setenv(projectCaptureMarker, "after")
}

func TestProjectEnvironmentCaptureIsSharedDuringInitialization(t *testing.T) {
	for _, childFirst := range []bool{false, true} {
		name := "入口应用"
		if childFirst {
			name = "子应用先初始化"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(projectCaptureMarker, "before")
			t.Setenv("ZZ_CAPTURE_SWITCH", `[{}]`)
			base := t.TempDir()
			writeTestAppConfigFiles(t, base)
			owner := NewConsoleAppUninitialized(base)
			t.Cleanup(func() { _ = owner.Close() })
			if err := owner.Config().Set("thinkgo.capture_marker", "fallback"); err != nil {
				t.Fatal(err)
			}
			if err := owner.Config().Set("zz_capture_switch", []projectCaptureSwitch{}); err != nil {
				t.Fatal(err)
			}
			current := owner
			if childFirst {
				writeNativeApplicationConfig(t, base, "index", "website")
				if err := owner.RegisterApplications(func(*App) error { return nil }, ApplicationDefinition{Name: "index", Register: func(*App) error { return nil }}); err != nil {
					t.Fatal(err)
				}
				apps, err := owner.BuildApplications()
				if err != nil {
					t.Fatal(err)
				}
				current = apps["index"]
			}
			if err := current.Initialize(); err != nil {
				t.Fatal(err)
			}
			if os.Getenv(projectCaptureMarker) != "after" {
				t.Fatal("业务解码回调未修改宿主环境")
			}
			projectValue := current.ProjectConfig()["thinkgo"].(map[string]any)["capture_marker"]
			if current.Config().Get("thinkgo.capture_marker") != "before" || current.Env().Get(projectCaptureMarker) != "before" || projectValue != "before" {
				t.Fatalf("项目、当前配置与环境版本不一致: project=%v config=%v env=%v", projectValue, current.Config().Get("thinkgo.capture_marker"), current.Env().Get(projectCaptureMarker))
			}
		})
	}
}
