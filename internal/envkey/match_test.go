package envkey

import (
	"os"
	"testing"
)

// TestMatchesFollowsProcessLookup 直接以当前操作系统的环境查询判断大小写别名。
func TestMatchesFollowsProcessLookup(t *testing.T) {
	const name = "THINKGO_INTERNAL_ENVKEY_TEST"
	t.Setenv(name, "selected")
	for _, other := range []string{name, "thinkgo_internal_envkey_test", "ThinkGo_Internal_EnvKey_Test", name + "_OTHER"} {
		want := os.Getenv(other) == "selected"
		if Matches(other, name) != want {
			t.Fatalf("环境键 %s 的匹配结果与系统不一致", other)
		}
	}
}
