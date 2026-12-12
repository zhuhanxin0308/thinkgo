package asynq_test

import (
	"fmt"
	"time"

	asynqqueue "github.com/zhuhanxin0308/thinkgo/v3/queue/asynq"
)

func ExampleWorkerConfig_capacityPlanning() {
	// 应用拥有这些预算。峰值实例数包含滚动升级时同时在线的新旧 Worker。
	const peakWorkers = 4
	const connectionsPerTask = 2
	const clusterDB = (128 - 32) / peakWorkers / connectionsPerTask
	const perWorkerDB = (20 - 4) / connectionsPerTask

	prepare := func(requested, spareHTTP int) (asynqqueue.WorkerConfig, error) {
		// 本例每个任务最多同时持有一个上游请求；这些并发配额为整组 Worker 共用。
		budget := min(1024, clusterDB, perWorkerDB, spareHTTP/peakWorkers)
		if requested < 1 || requested > budget {
			return asynqqueue.WorkerConfig{}, fmt.Errorf("并发 %d 超出可用预算 %d", requested, budget)
		}
		return asynqqueue.WorkerConfig{
			Concurrency:       requested,
			Queues:            map[string]int{"default": 1},
			ShutdownTimeout:   30 * time.Second,
			TaskCheckInterval: time.Second,
		}, nil
	}

	config, _ := prepare(8, 36)
	fmt.Println(config.Concurrency)
	_, over := prepare(9, 36)
	fmt.Println(over)
	_, noCapacity := prepare(1, 3)
	fmt.Println(noCapacity)
	// Output:
	// 8
	// 并发 9 超出可用预算 8
	// 并发 1 超出可用预算 0
}
