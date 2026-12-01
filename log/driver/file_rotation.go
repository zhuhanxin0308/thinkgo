package driver

import (
	"math"
	"os"
	"path/filepath"
	"strconv"
)

// segmentCapacityIndex 仅在一批同日期写入持有目录锁时有效。
// 线段树在每个区间保存最大剩余空间，可从左到右跳过整个不足区间。
type segmentCapacityIndex struct {
	tree    []int64
	count   int
	current int
}

func (index *segmentCapacityIndex) set(segment int, remaining int64) {
	leaves := len(index.tree) / 2
	if segment >= leaves {
		// 已观察的段总是连续的，新增段只需扩容一倍。
		size := max(1, leaves*2)
		tree := make([]int64, size*2)
		copy(tree[size:], index.tree[leaves:])
		for node := size - 1; node > 0; node-- {
			tree[node] = max(tree[node*2], tree[node*2+1])
		}
		index.tree, leaves = tree, size
	}
	index.count = max(index.count, segment+1)
	node := leaves + segment
	index.tree[node] = remaining
	for node /= 2; node > 0; node /= 2 {
		index.tree[node] = max(index.tree[node*2], index.tree[node*2+1])
	}
}

func (index *segmentCapacityIndex) firstFit(required int64) int {
	if index.count == 0 || index.tree[1] < required {
		return index.count
	}
	leaves, node := len(index.tree)/2, 1
	for node < leaves {
		node *= 2
		if index.tree[node] < required {
			node++
		}
	}
	return node - leaves
}

func (d *File) remainingSegmentCapacity(size int64) int64 {
	if size == 0 {
		// 空段遵循现有合同，允许首条记录超过单段大小。
		return math.MaxInt64
	}
	return max(0, d.maxFileSize-size)
}

func (d *File) selectFileSegment(date string, incoming int64, index *segmentCapacityIndex, stat func(string) (os.FileInfo, error)) (string, int, error) {
	required := max(1, incoming)
	first := 0
	if index != nil {
		first = index.firstFit(required)
	}
	for segment := first; ; segment++ {
		name := date
		if segment != 0 {
			name += "_" + strconv.Itoa(segment)
		}
		path := filepath.Join(d.path, name+".log")
		if index != nil && segment < index.count {
			return path, segment, nil
		}
		info, err := stat(path)
		remaining := int64(math.MaxInt64)
		if err == nil {
			remaining = d.remainingSegmentCapacity(info.Size())
		} else if !os.IsNotExist(err) {
			return "", 0, err
		}
		if index != nil {
			index.set(segment, remaining)
		}
		if remaining >= required {
			return path, segment, nil
		}
	}
}
