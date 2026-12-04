package route

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

// TestRequestPathPartsOwnDecodedStorage 验证重新解析不受既有结果的影响，且每段只解码一次。
func TestRequestPathPartsOwnDecodedStorage(t *testing.T) {
	for _, tc := range []struct {
		name, path, normalized string
		parts                  []string
		removeSlash            bool
		trailingSlash          bool
	}{
		{"root", "/", "/", []string{}, false, false},
		{"ordinary", "/api/catalog/items", "/api/catalog/items", []string{"api", "catalog", "items"}, false, false},
		{"keep slash", "/api/%E5%95%86%E5%93%81/two%20words/%2520/", "/api/商品/two words/%20/", []string{"api", "商品", "two words", "%20"}, false, true},
		{"remove slash", "/api/%E5%95%86%E5%93%81/two%20words/%2520/", "/api/商品/two words/%20", []string{"api", "商品", "two words", "%20"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := httptest.NewRequest(http.MethodGet, "http://example.test"+tc.path, nil)
			request := fwcontext.MustNewRequest(raw)
			originalURL := *raw.URL
			for range 2 {
				parts, normalized, trailingSlash, err := requestPathPartsWithOptions(request, tc.removeSlash)
				if err != nil || !slices.Equal(parts, tc.parts) || normalized != tc.normalized || trailingSlash != tc.trailingSlash {
					t.Fatalf("路径段、规范路径或末尾斜杠不符: %q %q %t %v", parts, normalized, trailingSlash, err)
				}
				if len(parts) != 0 {
					parts[0] = "different"
				}
				if *raw.URL != originalURL {
					t.Fatalf("解析修改了原始请求 URL: %s != %s", raw.URL, &originalURL)
				}
			}
		})
	}
}
