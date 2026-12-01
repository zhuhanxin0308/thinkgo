package env

import (
	"strconv"
	"testing"
)

func TestReplaceSnapshotOwnsBothLayers(t *testing.T) {
	const fileKey, processKey = "THINKGO_TEST_FILE_ONLY", "THINKGO_TEST_PROCESS_ONLY"
	t.Setenv(processKey, "before")
	var source, target Env
	source.data = map[string]string{fileKey: "from-file"}
	source.ReplaceWithSnapshot(&source)
	t.Setenv(processKey, "after")
	target.ReplaceWithSnapshot(&source)
	source.data[fileKey], source.processSnapshot[processKey] = "changed", "changed"
	if target.Get(fileKey) != "from-file" || target.Get(processKey) != "before" {
		t.Fatal("自身替换或独立目标没有保留一致的两层环境")
	}
	target.data[fileKey], target.processSnapshot[processKey] = "target", "target"
	if source.Get(fileKey) != "changed" || source.Get(processKey) != "changed" {
		t.Fatal("目标修改影响了来源")
	}
	target.ReplaceWithSnapshot(nil)
	if len(target.All()) != 0 || target.Get(processKey) != "" {
		t.Fatal("空快照必须清除旧键并保持冻结")
	}
}

// BenchmarkReplaceFrozenEnvironment 对文件和进程两层均有配置的冻结来源测量替换分配。
func BenchmarkReplaceFrozenEnvironment(b *testing.B) {
	for _, size := range []int{128, 4096} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			source := &Env{data: make(map[string]string, size), processSnapshot: make(map[string]string, size)}
			for i := range size {
				key := strconv.Itoa(i)
				source.data[key], source.processSnapshot[key] = "file", "process"
			}
			var target Env
			b.ReportAllocs()
			for b.Loop() {
				target.ReplaceWithSnapshot(source)
			}
		})
	}
}
