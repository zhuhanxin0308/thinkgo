package http

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	fwcontext "github.com/zhuhanxin0308/thinkgo/v3/context"
)

// TestEmptyJSONReadDispatch 保证业务分发按实际正文判断，HEAD 仍不发送响应体。
func TestEmptyJSONReadDispatch(t *testing.T) {
	app := newTestHTTPApp(t, t.TempDir(), map[string]any{"enable": false})
	router := mustHTTPRoute(t, app)
	calls := 0
	action := func(req *fwcontext.Request) *fwcontext.Response {
		calls++
		return fwcontext.NewResponse().Content(req.Get("page"))
	}
	if _, err := router.Get("/items", action); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Head("/items", action); err != nil {
		t.Fatal(err)
	}
	h := newTestHTTPHandler(t, app)
	for _, tc := range []struct {
		method string
		body   io.Reader
		status int
	}{
		{http.MethodGet, nil, http.StatusOK},
		{http.MethodGet, http.NoBody, http.StatusOK},
		{http.MethodHead, nil, http.StatusOK},
		{http.MethodGet, io.NopCloser(strings.NewReader("")), http.StatusOK},
		{http.MethodGet, strings.NewReader("{}"), http.StatusOK},
		{http.MethodGet, strings.NewReader(" "), http.StatusBadRequest},
		{http.MethodGet, strings.NewReader("{"), http.StatusBadRequest},
		{http.MethodHead, strings.NewReader("[]"), http.StatusBadRequest},
	} {
		req := httptest.NewRequest(tc.method, "/items?page=2", tc.body)
		req.Header.Set("Content-Type", "application/json")
		if req.ContentLength < 0 {
			req.TransferEncoding = []string{"chunked"}
		}
		w := httptest.NewRecorder()
		calls = 0
		h.ServeHTTP(w, req)
		if w.Code != tc.status || (calls == 1) != (tc.status == http.StatusOK) {
			t.Errorf("%s 长度 %d，状态 %d，业务调用 %d 次", tc.method, req.ContentLength, w.Code, calls)
		}
		if tc.method == http.MethodHead && w.Body.Len() != 0 {
			t.Error("HEAD 不应发送正文")
		}
		if tc.method == http.MethodGet && tc.status == http.StatusOK && w.Body.String() != "2" {
			t.Error("查询参数丢失")
		}
	}
}
