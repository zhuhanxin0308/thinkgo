package db

import (
	"fmt"
	"strings"
)

// PredicateKind 区分可移植条件和仅适用于 SQL 的显式表达式。
type PredicateKind uint8

const (
	PredicateComparison PredicateKind = iota + 1
	PredicateBoolean
	PredicateColumn
	PredicateExpression
	PredicateRaw
	PredicateFalse
	// PredicateLikeLiteral matches literal text using the backend's LIKE collation, not pattern syntax.
	PredicateLikeLiteral
)

// PredicateNode 是驱动可以读取的条件树快照，字段名尚未进行后端引用。
// SQL 仅用于 Raw 和显式 SQL 表达式，普通条件没有 SQL 文本中间表示。
type PredicateNode struct {
	Kind       PredicateKind
	Field      string
	Operator   string
	Values     []interface{}
	Children   []PredicateNode
	RightField string
	SQL        string
}

func clonePredicateNodes(nodes []PredicateNode) ([]PredicateNode, error) {
	if nodes == nil {
		return nil, nil
	}
	cloned := make([]PredicateNode, len(nodes))
	for index, node := range nodes {
		var err error
		cloned[index], err = clonePredicateNode(node)
		if err != nil {
			return nil, err
		}
	}
	return cloned, nil
}

func clonePredicateNode(node PredicateNode) (PredicateNode, error) {
	var err error
	node.Values, err = cloneDatabaseValues(node.Values)
	if err != nil {
		return PredicateNode{}, err
	}
	node.Children, err = clonePredicateNodes(node.Children)
	return node, err
}

// comparisonNode 只组装临时节点，查询和条件组在保存节点时统一创建受控快照。
func comparisonNode(field, operator string, values ...interface{}) PredicateNode {
	return PredicateNode{Kind: PredicateComparison, Field: field, Operator: operator, Values: values}
}

// appendPredicateNode 保持 WhereOr 与前一项组合的既有规则，嵌套节点始终保留分组边界。
func appendPredicateNode(nodes []PredicateNode, connector string, node PredicateNode) []PredicateNode {
	if connector == "OR" && len(nodes) > 0 {
		last := len(nodes) - 1
		nodes[last] = PredicateNode{Kind: PredicateBoolean, Operator: "OR", Children: []PredicateNode{nodes[last], node}}
		return nodes
	}
	return append(nodes, node)
}

func predicateNodeSQL(node PredicateNode, builder Builder, dialects ...string) (string, []interface{}, error) {
	return renderPredicateNodeSQL(node, builder, true, dialects...)
}

// redrawPredicateSQL 在当前方言重新渲染已绑定的条件树。使用同一输出缓冲，
// 防止左结合 OR 在每层都复制已经渲染的整棵左子树；不复用旧方言的 SQL。
func redrawPredicateSQL(node PredicateNode, builder Builder, left, right string) (string, error) {
	var out strings.Builder
	// 旧 SQL 只提供长度提示；可变方言可能改变输出大小。限制预留量，
	// 避免较长的旧标识符让实际很短的新查询保留大缓冲，并防止求和溢出。
	const maxHint = 4096
	out.Grow(min(maxHint, min(len(left), maxHint)+min(len(right), maxHint)+len("( OR )")))
	if err := writePredicateSQL(&out, node, builder); err != nil {
		return "", err
	}
	return out.String(), nil
}

func writePredicateSQL(out *strings.Builder, node PredicateNode, builder Builder) error {
	// 编译器生成的布尔节点仅表达分组。其他形状、叶节点仍使用统一的
	// 方言渲染器，以保留参数快照预算、Raw 复核及扩展构造器的调用顺序。
	if node.Kind != PredicateBoolean || len(node.Children) == 0 || len(node.Values) != 0 || node.Field != "" {
		text, _, err := renderPredicateNodeSQL(node, builder, false)
		if err != nil {
			return err
		}
		out.WriteString(text)
		return nil
	}

	out.WriteByte('(')
	for index, child := range node.Children {
		if index != 0 {
			out.WriteByte(' ')
			out.WriteString(node.Operator)
			out.WriteByte(' ')
		}
		if err := writePredicateSQL(out, child, builder); err != nil {
			return err
		}
	}
	out.WriteByte(')')
	return nil
}

// 只重绘 SQL 时可直接读取已保存的单节点值。复杂参数列表仍按原快照规则校验整组预算。
func renderPredicateNodeSQL(node PredicateNode, builder Builder, bind bool, dialects ...string) (string, []interface{}, error) {
	values := node.Values
	var bindings []interface{}
	if bind || len(values) > maxDatabaseValueNodes || !databaseSingleNodeValues(values) {
		var err error
		values, err = cloneDatabaseValues(values)
		if err != nil {
			return "", nil, err
		}
		if bind {
			bindings = values
		}
	}
	var quote func(string) string
	if builder != nil {
		quote = builder.QuoteIdentifier
	}
	field := node.Field
	if quote != nil && field != "" {
		field = quote(field)
	}
	switch node.Kind {
	case PredicateFalse:
		return "1 = 0", nil, nil
	case PredicateBoolean:
		clauses := make([]string, 0, len(node.Children))
		var childBindings []interface{}
		for _, child := range node.Children {
			clause, args, err := renderPredicateNodeSQL(child, builder, bind, dialects...)
			if err != nil {
				return "", nil, err
			}
			clauses = append(clauses, clause)
			childBindings = append(childBindings, args...)
		}
		if len(clauses) == 0 {
			return "", nil, fmt.Errorf("%w: 条件组不能为空", ErrInvalidQuery)
		}
		return "(" + strings.Join(clauses, " "+node.Operator+" ") + ")", childBindings, nil
	case PredicateColumn:
		right := node.RightField
		if quote != nil {
			right = quote(right)
		}
		return field + " " + node.Operator + " " + right, nil, nil
	case PredicateRaw:
		dialect := sqlBuilderDialect(builder)
		if len(dialects) > 0 {
			dialect = dialects[0]
		}
		if err := validateRawClause(node.SQL, len(node.Values), "where", dialect); err != nil {
			return "", nil, err
		}
		return node.SQL, bindings, nil
	case PredicateExpression:
		expression := node.SQL
		if quote != nil {
			expression = quoteConditionIdentifiers(expression, quote)
		}
		return field + " " + node.Operator + " " + expression, bindings, nil
	case PredicateLikeLiteral:
		return literalLikeSQL(node, field, builder, bind)
	case PredicateComparison:
		switch node.Operator {
		case "IS NULL", "IS NOT NULL":
			return field + " " + node.Operator, nil, nil
		case "BETWEEN":
			return field + " BETWEEN ? AND ?", bindings, nil
		case "IN", "NOT IN":
			marks := make([]string, len(node.Values))
			for index := range marks {
				marks[index] = "?"
			}
			return field + " " + node.Operator + " (" + strings.Join(marks, ", ") + ")", bindings, nil
		default:
			// 原生驱动也使用此函数生成条件缓存，只有 SQL 构造器或显式 SQL 编译应用 NULL 规则。
			if len(values) == 1 && values[0] == nil && (builder != nil || len(dialects) > 0) {
				switch node.Operator {
				case "=", "IS":
					return field + " IS NULL", nil, nil
				case "!=", "<>", "IS NOT":
					return field + " IS NOT NULL", nil, nil
				default:
					return "", nil, fmt.Errorf("%w: 操作符 %q 不接受 NULL 值", ErrInvalidQuery, node.Operator)
				}
			}
			return field + " " + node.Operator + " ?", bindings, nil
		}
	default:
		return "", nil, fmt.Errorf("%w: 未知条件节点", ErrInvalidQuery)
	}
}
