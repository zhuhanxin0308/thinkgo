package context

import (
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// 多个首次读取与 SERVER 替换重叠；全部返回之后，派生值和 Root 调用者都必须看到新来源。
func TestBaseFileKeepsLatestPublishedServer(t *testing.T) {
	old := map[string]any{
		"SCRIPT_FILENAME": "/srv/old.php",
		"SCRIPT_NAME":     "/" + strings.Repeat("old\\", 4096) + "old.php",
	}
	newServer := map[string]any{"SCRIPT_FILENAME": "/srv/new.php", "SCRIPT_NAME": "/new/new.php"}
	for _, clear := range []bool{false, true} {
		for range 120 {
			req := MustNewRequest(httptest.NewRequest(http.MethodGet, "/new/new.php/orders", nil)).WithServer(old)
			var readers sync.WaitGroup
			for range 4 {
				readers.Go(func() { _ = req.BaseFile() })
			}
			runtime.Gosched()
			next, expected, root := newServer, "/new/new.php", "/new"
			if clear {
				next, expected, root = nil, "", ""
			}
			if err := req.WithServerStrict(next); err != nil {
				t.Fatal(err)
			}
			readers.Wait()
			if got := req.BaseFile(); got != expected {
				t.Fatalf("替换及所有在途读取结束后，仍使用旧脚本：got 长度 %d，期望 %q", len(got), expected)
			}
			if got := req.RootUrl(); got != root {
				t.Fatalf("脚本替换后 RootUrl=%q，期望 %q", got, root)
			}
		}
	}
}

func TestBaseFileReadsRequestHeadersOnlyWithoutServerOverride(t *testing.T) {
	for _, overrideHeaders := range []bool{false, true} {
		raw := httptest.NewRequest(http.MethodGet, "/site/index.php/list", nil)
		raw.Header.Set("Script-Filename", "/srv/index.php")
		raw.Header.Set("Script-Name", "/site/index.php")
		request := MustNewRequest(raw)
		want := "/site/index.php"
		if overrideHeaders {
			request.WithHeader(map[string]string{"Script-Filename": "/srv/home.php", "Script-Name": "/site/home.php"})
			want = "/site/home.php"
		}
		if got := request.BaseFile(); got != want {
			t.Fatalf("脚本头来源错误：%q，期望 %q", got, want)
		}
		request.WithServer(nil)
		if request.BaseFile() != "" || request.Root() != "" {
			t.Fatal("清空 SERVER 后错误回退到了旧脚本头")
		}
	}
}
