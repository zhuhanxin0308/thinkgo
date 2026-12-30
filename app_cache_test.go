package framework

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/cache"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/cacheconfig"
)

// TestInitializeDoesNotFallbackFromInvalidCacheConfig 验证应用启动不会把非法缓存配置静默替换成文件驱动。
func TestInitializeDoesNotFallbackFromInvalidCacheConfig(t *testing.T) {
	basePath := t.TempDir()
	writeTestAppConfigFiles(t, basePath)
	invalidCache := `{
  "default": "file",
  "stores": {
    "file": {"type": "file", "path": "./runtime/cache", "expire": -1}
  }
}`
	if err := os.WriteFile(filepath.Join(basePath, "config", "cache.json"), []byte(invalidCache), 0o600); err != nil {
		t.Fatalf("写入非法缓存配置失败: %v", err)
	}
	app, _ := initializeTestConsoleApp(t, basePath)
	if startupErr := app.StartupError(); startupErr == nil || !strings.Contains(startupErr.Error(), "初始化缓存失败") {
		t.Fatalf("非法缓存配置未进入启动错误: %v", startupErr)
	}
	if _, _, err := app.cache.Get("key"); !errors.Is(err, cache.ErrCacheDriverNotConfigured) {
		t.Fatalf("非法配置后不应安装隐式回退驱动，实际为 %v", err)
	}
}

func TestAppCacheRejectsOverflowingExpireBeforeCreatingFileStore(t *testing.T) {
	if strconv.IntSize < 64 {
		t.Skip("此秒数在 32 位平台已由整数解析拒绝")
	}
	app := NewAppUninitialized(t.TempDir())
	t.Cleanup(func() { _ = app.Close() })
	const directory = "overflow-cache"
	// 这个秒数在 int64 中合法，乘以 time.Second 后会回绕到微小的正有效期。
	expire := json.Number("18446744074")
	manager, err := cacheconfig.New(app.BasePath, app.ApplicationRuntimePath(), map[string]interface{}{
		"default": "disk",
		"stores": map[string]interface{}{
			"disk": map[string]interface{}{"type": "file", "path": directory, "expire": expire},
		},
	})
	if manager != nil {
		_ = manager.Close()
	}
	if manager != nil || !errors.Is(err, cache.ErrInvalidCacheTTL) || !strings.Contains(err.Error(), "disk") ||
		!strings.Contains(err.Error(), "expire") {
		t.Errorf("溢出的有效期应在启动配置中返回明确错误: %v", err)
	}
	path := filepath.Join(app.ApplicationRuntimePath(), directory)
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("非法有效期不应创建缓存目录: %v", err)
	}
}

func TestAppMemoryBudgetLocalTimestampFromCacheJSON(t *testing.T) {
	root := t.TempDir()
	writeBatch5BaseConfigs(t, root, `{"app_name":"budget-time","app_env":"test"}`)
	if err := os.WriteFile(filepath.Join(root, "config", "cache.json"), []byte(`{"default":"memory","stores":{"memory":{"type":"memory","max_entries":64,"max_value_bytes":16384,"max_bytes":1048576,"max_locks":8}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	app := NewAppUninitialized(root)
	t.Cleanup(func() { _ = app.Close() })
	if err := app.Initialize(); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	type event struct {
		At  time.Time
		IDs []int
	}
	input := []event{{At: now, IDs: []int{7}}}
	if err := app.Cache().Set("stamp", input, time.Minute); err != nil {
		t.Fatal(err)
	}
	input[0].IDs[0] = 8
	got, found, err := app.Cache().Get("stamp")
	if err != nil || !found {
		t.Fatalf("timestamp not found: %v, %v", found, err)
	}
	entry := got.([]event)[0]
	if entry.At != now || entry.IDs[0] != 7 {
		t.Fatalf("timestamp or nested copy changed: %+v", entry)
	}
}
