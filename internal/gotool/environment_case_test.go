package gotool

import (
	"runtime"
	"slices"
	"testing"
)

func TestPrepareEnvPreservesPlatformKeyIdentity(t *testing.T) {
	for _, lowerLast := range []bool{false, true} {
		settings := []string{"gotoolchain=local+auto", "GOTOOLCHAIN=local"}
		if lowerLast {
			slices.Reverse(settings)
		}
		settings = append(settings, "gowork=separate", "GOWORK=replace")
		result := PrepareEnv(nil, settings)
		want := "local"
		if runtime.GOOS == "windows" && lowerLast {
			want = "auto"
		}
		if got, ok := lookupEnv(result, "GOTOOLCHAIN"); !ok || got != want {
			t.Errorf("子进程工具链选择错误: %q", result)
		}
		if !slices.Contains(result, "GOWORK=off") || slices.Contains(result, "GOWORK=replace") {
			t.Errorf("子进程工作区未关闭: %q", result)
		}
		if runtime.GOOS != "windows" && (!slices.Contains(result, settings[0]) || !slices.Contains(result, settings[1]) || !slices.Contains(result, "gowork=separate")) {
			t.Errorf("大小写敏感平台应保留独立环境键: %q", result)
		}
	}
}
