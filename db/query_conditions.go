package db

import (
	"bytes"
	"slices"
)

// queryConditions 保存最后一次追加的条件与已经发布的只读前缀。
// 批量 WhereFields 共用一个块。有效查询有条件时，最后一块非空。
type queryConditions struct {
	previous     *queryConditions
	priorClauses int
	priorArgs    int
	where        []string
	args         []interface{}
	nodes        []PredicateNode
	nodeBuilder  Builder
}

func (c *queryConditions) clauseCount() int   { return c.priorClauses + len(c.where) }
func (c *queryConditions) argumentCount() int { return c.priorArgs + len(c.args) }

func (c *queryConditions) startBlock(capacity int) {
	if len(c.where) != 0 {
		previous := *c
		*c = queryConditions{
			previous:     &previous,
			priorClauses: c.clauseCount(),
			priorArgs:    c.argumentCount(),
			nodeBuilder:  c.nodeBuilder,
		}
	}
	if capacity > 0 {
		c.where = make([]string, 0, capacity)
		c.args = make([]interface{}, 0, capacity)
		c.nodes = make([]PredicateNode, 0, capacity)
	}
}

// OR 会替换最后一个条件。仅复制最后一块的切片，新子树引用已有的只读节点。
func (c *queryConditions) detachLastBlock() {
	c.where = slices.Clone(c.where)
	c.args = slices.Clone(c.args)
	c.nodes = slices.Clone(c.nodes)
}

// sqlParts 只在需要 SQL 时展开只读片段，按累计偏移恢复顺序，长链不递归。
func (c *queryConditions) sqlParts() ([]string, []any) {
	if c.previous == nil {
		return c.where, c.args
	}
	where := make([]string, c.clauseCount())
	args := make([]any, c.argumentCount())
	for block := c; block != nil; block = block.previous {
		copy(where[block.priorClauses:], block.where)
		copy(args[block.priorArgs:], block.args)
	}
	return where, args
}

func (c *queryConditions) fullPredicate() Predicate {
	result := Predicate{builder: c.nodeBuilder, nodes: c.nodes}
	if c.previous != nil {
		result.nodes = make([]PredicateNode, c.clauseCount())
		for block := c; block != nil; block = block.previous {
			copy(result.nodes[block.priorClauses:], block.nodes)
		}
	}
	return result
}

// driverSQLParts 为方言及执行器交付独立数据，单块查询也不能公开其底层切片。
func (c *queryConditions) driverSQLParts() ([]string, []any, error) {
	where, args := c.sqlParts()
	if c.previous == nil {
		where, args = slices.Clone(where), slices.Clone(args)
	}
	return where, args, detachBoundValues(args)
}

func detachBoundValues(args []any) error {
	for index, value := range args {
		if data, ok := value.([]byte); ok {
			args[index] = bytes.Clone(data)
			continue
		}
		cloned, err := cloneDatabaseValue(value)
		if err != nil {
			return err
		}
		args[index] = cloned
	}
	return nil
}

// SQL 参数个数预算比快照节点预算更低。标量、时间和字节序列都各占一个节点，
// 其他值仍须在下一次派生时按原有共享节点预算检查整个参数列表。
func (q *Query) trackComplexArgs(args []any) {
	if q.complexWhereArgs {
		return
	}
	for _, value := range args {
		if !databaseSingleNodeValue(value) {
			q.complexWhereArgs = true
			return
		}
	}
}
