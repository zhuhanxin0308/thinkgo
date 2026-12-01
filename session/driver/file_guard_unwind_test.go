package driver

import (
	"errors"
	"os"
	"runtime"
	"testing"
	"time"
)

func TestFileSessionAbortedUpdateReleasesBothLocks(t *testing.T) {
	for _, exit := range []bool{false, true} {
		store, directory := newTestFileDriver(t)
		other, err := NewFile(directory)
		if err != nil {
			t.Fatal(err)
		}
		const id = "unwind-checkout"
		if err := store.Write(id, "original"); err != nil {
			t.Fatal(err)
		}
		stopped := errors.New("业务回调异常退出")
		finished := make(chan struct{})
		var recovered any
		returned := false
		go func() {
			defer close(finished)
			defer func() { recovered = recover() }()
			_ = store.Update(id, func(string, bool) (string, bool, error) {
				if exit {
					runtime.Goexit()
				}
				panic(stopped)
			})
			returned = true
		}()
		<-finished
		if returned || exit && recovered != nil || !exit && recovered != stopped {
			t.Fatalf("驱动改变了异常退出语义：Goexit=%v 返回=%v panic=%v", exit, returned, recovered)
		}
		// 独立实例需要重新获得内核锁，原实例还必须重新获得自己的本地分片。
		for _, reader := range []*File{other, store} {
			if value, found, err := reader.Read(id); err != nil || !found || value != "original" {
				t.Fatalf("异常退出后应能读回原值：%q %v %v", value, found, err)
			}
		}
	}
}

func TestFileSessionPartialAcquisitionLeavesWholeStoreUnchanged(t *testing.T) {
	store, directory := newTestFileDriver(t)
	other, err := NewFile(directory)
	if err != nil {
		t.Fatal(err)
	}
	const id = "checkout"
	last := fileSessionLockShardCount - 1
	if fileSessionLockShard(id) == last {
		t.Fatal("已写入的业务记录须位于故障分片之前")
	}
	if err := store.Write(id, "saved"); err != nil {
		t.Fatal(err)
	}
	// 最后一个锁路径错误，先前已取得的所有分片都必须释放，清理不得部分生效。
	path := store.shardGuardPath(last)
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.Clear(); !errors.Is(err, ErrUnsafeSessionFile) {
		t.Fatalf("清空时未保留锁文件错误：%v", err)
	}
	if removed, err := store.GC(time.Nanosecond); !errors.Is(err, ErrUnsafeSessionFile) || removed != 0 {
		t.Fatalf("回收在取得所有锁之前产生了副作用：%d %v", removed, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if value, found, err := store.Read(id); err != nil || !found || value != "saved" {
		t.Fatalf("失败的全量操作改变了业务记录：%q %v %v", value, found, err)
	}
	for _, cleaner := range []*File{other, store} {
		if err := cleaner.Clear(); err != nil {
			t.Fatalf("故障消失后应可重新取得所有分片：%v", err)
		}
	}
}
