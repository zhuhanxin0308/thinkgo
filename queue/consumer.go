package queue

import "context"

// Consumer 的 Name 与生产端 Task.Type 一致。Queue 是传输队列名，空值沿用默认队列。
type Consumer struct {
	Name        string
	Queue       string
	Concurrency int
	Disabled    bool
}

func (c *Consumer) ConsumerSpec() *Consumer { return c }

// ConsumerHandler 定义应用消费者。Configure 只声明参数，Handle 接收已经校验的任务。
type ConsumerHandler interface {
	Configure()
	ConsumerSpec() *Consumer
	Handle(context.Context, Task) error
}
