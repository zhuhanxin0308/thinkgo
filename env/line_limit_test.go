package env

import (
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/dotenvtest"
)

func TestLoadLineContentBoundary(t *testing.T) {
	for _, end := range []string{"\n", "\r\n", ""} {
		for _, size := range []int{maxEnvLineBytes - 1, maxEnvLineBytes, maxEnvLineBytes + 1} {
			for _, bom := range []string{"", "\ufeff"} {
				t.Run(strconv.Quote(end)+"/"+strconv.Itoa(size)+"/"+strconv.Quote(bom), func(t *testing.T) {
					const key = "THINKGO_LINE_TEST"
					prefix := bom + key + "="
					value := strings.Repeat("a", size-len(prefix))
					file := filepath.Join(t.TempDir(), ".env")
					if err := dotenvtest.WriteFile(file, []byte(prefix+value+end)); err != nil {
						t.Fatal(err)
					}
					e := NewEnv()
					e.data[key] = "previous"
					err := e.Load(file)
					if size > maxEnvLineBytes {
						if !errors.Is(err, ErrEnvLineTooLong) || e.data[key] != "previous" {
							t.Fatalf("超限行应失败并保持原配置: %v", err)
						}
					} else if err != nil || e.data[key] != value {
						t.Fatalf("合法行被拒绝或未完整保存: %v", err)
					}
				})
			}
		}
	}
}
