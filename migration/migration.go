package migration

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

var (
	// ErrInvalidMigration 表示迁移定义、名称、校验和或上下文非法。
	ErrInvalidMigration = errors.New("invalid migration")
	// ErrDuplicateMigration 表示同名迁移被重复注册。
	ErrDuplicateMigration = errors.New("duplicate migration")
	// ErrMigrationRegistryFrozen 表示迁移注册表已进入只读执行阶段。
	ErrMigrationRegistryFrozen = errors.New("migration registry is frozen")
	// ErrMigrationDrift 表示已应用迁移的校验和与当前代码不同。
	ErrMigrationDrift = errors.New("applied migration checksum drift")
	// ErrMigrationMissing 表示数据库历史中的迁移在当前代码中不存在。
	ErrMigrationMissing = errors.New("applied migration definition missing")
	// ErrIrreversibleMigration 表示迁移没有定义回滚操作。
	ErrIrreversibleMigration = errors.New("migration is irreversible")
	// ErrMigrationLockUnavailable 表示无法取得数据库级迁移会话锁。
	ErrMigrationLockUnavailable = errors.New("migration lock unavailable")
	// ErrMigrationLockLost 表示当前持有者已经不能证明自己仍拥有迁移锁或最新 fencing token。
	ErrMigrationLockLost = errors.New("migration lock lost")
	// ErrMigrationOutcomeUnknown 表示无法确认外层迁移事务已提交或回滚，应核验持久状态。
	ErrMigrationOutcomeUnknown = errors.New("migration transaction outcome is unknown")
	// ErrMigrationLockRequired 表示数据库迁移写入绕过了受保护的固定会话。
	ErrMigrationLockRequired = errors.New("migration lock required")
	// ErrMigrationDirty 表示上一次迁移没有到达可证明的最终状态，需要人工核验后显式恢复。
	ErrMigrationDirty = errors.New("migration state is dirty")
	// ErrMigrationNotDirty 表示恢复目标已经处于明确的最终状态。
	ErrMigrationNotDirty = errors.New("migration state is not dirty")
)

var (
	migrationNamePattern     = regexp.MustCompile(`^[0-9]{12,20}_[a-z][a-z0-9_]{0,127}$`)
	migrationChecksumPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// RecoveryError 表示指定迁移的目标恢复操作已返回成功，后续全局校验或锁收尾仍有错误。
// 可通过 errors.Is 或 errors.As 继续检查剩余 dirty 记录、锁错误及数据库原因。
type RecoveryError struct {
	Name       string
	Resolution RecoveryResolution
	confirmed  bool
	cause      error
}

// CommitConfirmed 仅在框架能确认目标恢复已持久提交时返回 true。
// 返回 false 时应核验真实历史，外部存储可能已提交，也可能已回滚。
func (e *RecoveryError) CommitConfirmed() bool { return e != nil && e.confirmed }

func (e *RecoveryError) Error() string {
	if e == nil {
		return "迁移恢复后续检查或收尾失败"
	}
	state := "提交未确认"
	if e.confirmed {
		state = "已提交"
	}
	return fmt.Sprintf("迁移 %s 恢复为 %s 的目标操作已完成（%s），后续检查或收尾失败: %v", e.Name, e.Resolution, state, e.cause)
}

func (e *RecoveryError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// Executor 是迁移所需的可取消原生数据库执行契约，由 DB 和事务实现。
type Executor interface {
	QueryContext(context.Context, string, ...interface{}) ([]map[string]interface{}, error)
	ExecuteContext(context.Context, string, ...interface{}) (int64, error)
}

// Migration 是一个具有稳定名称、内容校验和和双向操作的数据库变更。
type Migration interface {
	Name() string
	Checksum() string
	Up(context.Context, Executor) error
	Down(context.Context, Executor) error
}

type definition struct {
	name          string
	checksum      string
	up            func(context.Context, Executor) error
	down          func(context.Context, Executor) error
	sqlSteps      *migrationSQLSteps
	transactional bool
}

// New 创建经过完整契约校验的程序化迁移。
func New(
	name string,
	checksum string,
	up func(context.Context, Executor) error,
	down func(context.Context, Executor) error,
) (Migration, error) {
	migration, err := newMigrationDefinition(name, checksum, up, down)
	if err != nil {
		return nil, err
	}
	return migration, nil
}

// NewTransactional 声明使用事务的 Go 数据迁移。MySQL 和 Oracle 只允许通过给定执行器运行单条 DML 或只读查询。
// 迁移不得通过其他连接写入，MySQL 业务表需要使用支持事务的存储引擎。
func NewTransactional(
	name string,
	checksum string,
	up func(context.Context, Executor) error,
	down func(context.Context, Executor) error,
) (Migration, error) {
	migration, err := newMigrationDefinition(name, checksum, up, down)
	if err != nil {
		return nil, err
	}
	migration.transactional = true
	return migration, nil
}

func newMigrationDefinition(name, checksum string, up, down func(context.Context, Executor) error) (*definition, error) {
	if !migrationNamePattern.MatchString(name) {
		return nil, fmt.Errorf("%w: 名称 %q 必须由时间序列、下划线和小写标识组成", ErrInvalidMigration, name)
	}
	if !migrationChecksumPattern.MatchString(checksum) {
		return nil, fmt.Errorf("%w: 迁移 %q 的校验和必须是 64 位小写 SHA-256", ErrInvalidMigration, name)
	}
	if up == nil {
		return nil, fmt.Errorf("%w: 迁移 %q 缺少 Up 操作", ErrInvalidMigration, name)
	}
	return &definition{name: name, checksum: checksum, up: up, down: down}, nil
}

func (migration *definition) Name() string {
	return migration.name
}

func (migration *definition) Checksum() string {
	return migration.checksum
}

func (migration *definition) Up(ctx context.Context, executor Executor) error {
	if ctx == nil {
		return fmt.Errorf("%w: 迁移 %q 的上下文为空", ErrInvalidMigration, migration.name)
	}
	return migration.up(ctx, executor)
}

func (migration *definition) Down(ctx context.Context, executor Executor) error {
	if ctx == nil {
		return fmt.Errorf("%w: 迁移 %q 的上下文为空", ErrInvalidMigration, migration.name)
	}
	if err := validateReversibleMigration(migration); err != nil {
		return err
	}
	return migration.down(ctx, executor)
}

// validateReversibleMigration 只判断由框架定义且确定缺少 Down 的迁移。
func validateReversibleMigration(current Migration) error {
	if migration, ok := current.(*definition); ok && migration.down == nil {
		return fmt.Errorf("%w: %s", ErrIrreversibleMigration, migration.name)
	}
	return nil
}

// compareMigrationNames 先比较下划线前的数字时间序列前缀，再比较后缀标识，
// 避免 12~20 位变长前缀因 ASCII '_' 大于数字导致后建迁移抢先执行。
func compareMigrationNames(left, right string) int {
	leftPrefix, leftSuffix, leftOK := strings.Cut(left, "_")
	rightPrefix, rightSuffix, rightOK := strings.Cut(right, "_")
	if !leftOK || !rightOK {
		return strings.Compare(left, right)
	}
	if cmp := strings.Compare(leftPrefix, rightPrefix); cmp != 0 {
		return cmp
	}
	return strings.Compare(leftSuffix, rightSuffix)
}

func parseHistoryAppliedAt(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02 15:04:05.999999999 -0700 MST",
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05.999999999",
	} {
		if parsed, err := time.Parse(layout, trimmed); err == nil {
			return parsed.UTC(), true
		}
	}
	return time.Time{}, false
}

// 同批时间全部可用才比较时刻。时间不完整或相等时，稳定排序保留存储给出的应用次序。
func orderAppliedHistory(history []History) map[int64]bool {
	times := make(map[string]time.Time, len(history))
	incomplete := make(map[int64]bool)
	for _, entry := range history {
		at, ok := parseHistoryAppliedAt(entry.AppliedAt)
		if !ok {
			incomplete[entry.Batch] = true
		}
		times[entry.AppliedAt] = at
	}
	slices.SortStableFunc(history, func(a, b History) int {
		if a.Batch != b.Batch || incomplete[a.Batch] {
			return cmp.Compare(a.Batch, b.Batch)
		}
		return times[a.AppliedAt].Compare(times[b.AppliedAt])
	})
	return incomplete
}
