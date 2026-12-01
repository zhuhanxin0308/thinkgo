package framework

import (
	"os"
	"testing"
	"testing/synctest"
)

func TestInvalidatedSingletonReturnsUnpublishedFileToBuilder(t *testing.T) {
	directory := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		container := NewContainer()
		const key = "export-file"
		entered, release := make(chan struct{}), make(chan struct{})
		container.Bind(key, func() (*os.File, error) {
			file, err := os.CreateTemp(directory, "report-")
			if err == nil {
				// 失败断言也不能遗留本测试打开的文件。
				t.Cleanup(func() { _ = file.Close() })
			}
			close(entered)
			<-release
			return file, err
		})
		type result struct {
			value any
			err   error
		}
		resolve := func(done chan<- result) {
			value, err := container.Make(key)
			done <- result{value, err}
		}
		builder, waiter := make(chan result, 1), make(chan result, 1)
		go resolve(builder)
		<-entered
		go resolve(waiter)
		synctest.Wait()
		container.Instance(key, "新服务")
		close(release)
		built, waited := <-builder, <-waiter
		file, ok := built.value.(*os.File)
		if !ok || file == nil || built.err == nil || waited.err != built.err || waited.value != nil {
			t.Fatalf("未发布的文件应交还构建者，等待者仅取得失效错误: builder=%+v waiter=%+v", built, waited)
		}
		if err := file.Close(); err != nil {
			t.Fatalf("构建者未取得可释放的文件: %v", err)
		}
		if value, err := container.Make(key); value != "新服务" || err != nil {
			t.Fatalf("失效构建影响了新绑定: %v, %v", value, err)
		}
	})
}
