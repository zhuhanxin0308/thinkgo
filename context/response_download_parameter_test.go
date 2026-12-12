package context

import (
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestDownloadExtendedFilenameRoundTrip 使用独立 MIME 解析器核验扩展参数的字符编码。
func TestDownloadExtendedFilenameRoundTrip(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "report.txt")
	if err := os.WriteFile(file, []byte("report"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"报告@2026.txt", "报告=2026.txt", "报告:2026.txt", "报告 2026.txt", "报告+2026.txt",
		"报告&2026.txt", "报告%2026.txt", "报告'2026.txt", "报告*2026.txt", "报告;2026.txt",
		"报告(2026).txt", "报告[2026].txt", "报告{2026}.txt", "报告😀.txt", "!#$&+-.^_`|~.txt",
	} {
		for _, safe := range []bool{false, true} {
			response := NewResponse()
			if safe {
				response.DownloadSafe(root, "report.txt", name)
			} else {
				response.Download(file, name)
			}
			recorder := httptest.NewRecorder()
			if err := response.Send(recorder); err != nil {
				t.Fatal(err)
			}
			media, parameters, err := mime.ParseMediaType(recorder.Header().Get("Content-Disposition"))
			if err != nil || media != "attachment" || parameters["filename"] != name {
				t.Errorf("safe=%v 文件名 %q 无法还原: media=%q parameters=%v err=%v", safe, name, media, parameters, err)
			}
		}
	}
}

// TestDownloadSafeReusesNormalizedRoot 覆盖配置空白、实际含空白目录及缺失目录，不削弱路径检查。
func TestDownloadSafeReusesNormalizedRoot(t *testing.T) {
	root := t.TempDir()
	directories := []string{"reports", "monthly reports"}
	if runtime.GOOS != "windows" {
		// Win32 会规范化目录片段末尾空白；仅在接受这种实际目录名的平台验证它。
		directories = append(directories, "reports ")
	}
	for _, child := range directories {
		directory := filepath.Join(root, child)
		if err := os.Mkdir(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "report.txt"), []byte("report"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 尾随目录分隔符保留路径片段本身的合法空白，同时兼容既有输入外围 TrimSpace 规则。
		directory += string(os.PathSeparator)
		for _, base := range []string{directory, " \t" + directory + " \t"} {
			recorder := httptest.NewRecorder()
			err := NewResponse().DownloadSafe(base, "report.txt", "report.txt").Send(recorder)
			if err != nil || recorder.Code != http.StatusOK || recorder.Body.String() != "report" {
				t.Errorf("解析和发送使用了不同根目录 %q: status=%d err=%v", base, recorder.Code, err)
			}
		}
	}
	recorder := httptest.NewRecorder()
	err := NewResponse().DownloadSafe(filepath.Join(root, "missing"), "report.txt", "report.txt").Send(recorder)
	if err == nil || recorder.Code != http.StatusNotFound {
		t.Fatalf("缺失目录合同改变: status=%d err=%v", recorder.Code, err)
	}
}
