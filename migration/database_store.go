package migration

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
)

const (
	defaultMigrationLockTimeout  = 30 * time.Second
	migrationCleanupTimeout      = 5 * time.Second
	sqliteMigrationSavepoint     = "thinkgo_internal_migration_step"
	migrationFailureOperation    = "operation_failed"
	migrationFailureFinalization = "finalization_failed"
	migrationFenceLockName       = "global"
)

// DatabaseStore 使用固定 SQL 会话、方言锁和 durable journal 持久化迁移状态。
type DatabaseStore struct {
	database        *db.DB
	dialect         string
	executor        Executor
	session         db.PinnedSQLConnection
	fencingToken    int64
	sqliteLocked    bool
	sqliteCommitted bool
	sessionMu       sync.Mutex
	lockErr         error
	savepointErr    error
	schemaOnce      sync.Once
	schemaGate      chan struct{}
	appliedTimeMu   sync.Mutex
	lastAppliedAt   time.Time
}

// 回执只描述实际目标在此刻已知的提交和收尾状态，调用方仍可持有尚未提交的事务。
func (store *DatabaseStore) recoveryLockResult(outerErr error) (bool, error) {
	store.sessionMu.Lock()
	confirmed := store.dialect != "sqlite" || store.sqliteCommitted
	nativeErr := store.lockErr
	store.sessionMu.Unlock()
	// 透明锁可原样返回错误。只按可比较值直接判等，外部 Is 方法可能把不同错误视为等价。
	if nativeErr == nil || sameMigrationCause(outerErr, nativeErr) {
		return confirmed, outerErr
	}
	if outerErr == nil {
		return confirmed, nativeErr
	}
	return confirmed, errors.Join(nativeErr, outerErr)
}

// 比对实际错误值，不调用第三方 Is。不可比较时宁可保留原始原因，也不掩盖驱动错误。
func sameMigrationCause(err, cause error) bool {
	return cause != nil && reflect.ValueOf(cause).Comparable() && err == cause
}

// 仅当实际解包链已经带有这次保存点故障时去重；同样的错误文字不保证能取出原始驱动错误。
func containsMigrationCause(err, cause error) bool {
	for err != nil {
		if sameMigrationCause(err, cause) {
			return true
		}
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			err = wrapped.Unwrap()
		case interface{ Unwrap() []error }:
			return slices.ContainsFunc(wrapped.Unwrap(), func(child error) bool { return containsMigrationCause(child, cause) })
		default:
			return false
		}
	}
	return false
}

// NewDatabaseStore 为受支持的 SQL 方言创建迁移存储。
func NewDatabaseStore(database *db.DB) (*DatabaseStore, error) {
	if database == nil {
		return nil, fmt.Errorf("%w: 数据库为空", ErrInvalidMigration)
	}
	dialect := database.DialectName()
	if _, _, err := migrationTableStatements(dialect); err != nil {
		return nil, err
	}
	return &DatabaseStore{database: database, dialect: dialect}, nil
}

// Ensure 并发安全地确保迁移历史表存在，并在创建竞争后复查真实状态。
func (store *DatabaseStore) Ensure(ctx context.Context) error {
	if store == nil || store.database == nil || ctx == nil {
		return fmt.Errorf("%w: 迁移存储或上下文为空", ErrInvalidMigration)
	}
	store.schemaOnce.Do(func() { store.schemaGate = make(chan struct{}, 1) })
	select {
	case <-ctx.Done():
		return ctx.Err()
	case store.schemaGate <- struct{}{}:
		defer func() { <-store.schemaGate }()
	}
	// 取消与获得资格可能同时发生；取消的调用不能进入目录查询。
	if err := ctx.Err(); err != nil {
		return err
	}
	definitions, err := migrationTableDefinitions(store.dialect)
	if err != nil {
		return err
	}
	for _, definition := range definitions {
		exists, existsErr := store.tableExists(ctx, definition)
		if existsErr != nil {
			return existsErr
		}
		if !exists {
			if _, createErr := store.activeExecutor().ExecuteContext(ctx, definition.createSQL); createErr != nil {
				exists, checkErr := store.tableExists(ctx, definition)
				if checkErr != nil || !exists {
					return fmt.Errorf("创建迁移表 %s 失败: %w", definition.name, createErr)
				}
			}
		}
	}
	return nil
}

func (store *DatabaseStore) tableExists(ctx context.Context, definition migrationTableDefinition) (bool, error) {
	name := definition.name
	if store.dialect == "oracle" {
		name = strings.ToUpper(name)
	}
	rows, err := store.activeExecutor().QueryContext(ctx, definition.existsSQL, name)
	if err != nil {
		return false, fmt.Errorf("检查迁移表 %s 失败: %w", definition.name, err)
	}
	return len(rows) > 0, nil
}

// Inspect 只读检查迁移历史表；表不存在时返回 initialized=false，不创建任何对象。
func (store *DatabaseStore) Inspect(ctx context.Context) ([]History, bool, error) {
	if store == nil || store.database == nil || ctx == nil {
		return nil, false, fmt.Errorf("%w: 迁移存储或上下文为空", ErrInvalidMigration)
	}
	definitions, err := migrationTableDefinitions(store.dialect)
	if err != nil {
		return nil, false, err
	}
	exists, err := store.tableExists(ctx, definitions[0])
	if err != nil || !exists {
		return nil, false, err
	}
	history, err := store.Applied(ctx)
	return history, true, err
}

// Applied 按批次返回历史。同批时间不足时，SQLite 保留插入顺序，其余方言按名称供诊断展示。
func (store *DatabaseStore) Applied(ctx context.Context) ([]History, error) {
	if store == nil || store.database == nil || ctx == nil {
		return nil, fmt.Errorf("%w: 迁移存储或上下文为空", ErrInvalidMigration)
	}
	columns := "SELECT name, checksum, batch, applied_at"
	order := " ORDER BY batch ASC, applied_at ASC, name ASC"
	switch store.dialect {
	case "sqlite":
		// 裸列保留驱动对合法时间和整数时间戳的解码；加号表达式同时提供 SQLite 原始存储值。
		columns += ", +applied_at AS stored_time"
		order = " ORDER BY batch ASC, rowid ASC"
	case "postgres":
		// lib/pq 可将无穷时间映射成任意有限时刻，必须同时保留服务端原值证据。
		columns += ", CASE WHEN CAST(applied_at AS TEXT) IN ('infinity', '-infinity') THEN CAST(applied_at AS TEXT) END AS unknown_applied_at"
	case "mysql":
		// 旧库零日期经 parseTime 解码后可能已经丢失原值。
		columns += ", CASE WHEN YEAR(applied_at) = 0 OR MONTH(applied_at) = 0 OR DAYOFMONTH(applied_at) = 0 THEN '' END AS unknown_applied_at"
	}
	rows, err := store.activeExecutor().QueryContext(ctx, columns+" FROM "+migrationHistoryTable+order)
	if err != nil {
		return nil, err
	}
	history := make([]History, 0, len(rows))
	for index, row := range rows {
		name, nameErr := migrationText(migrationRowValue(row, "name"))
		checksum, checksumErr := migrationText(migrationRowValue(row, "checksum"))
		batch, batchErr := migrationInt64(migrationRowValue(row, "batch"))
		appliedAt, appliedAtErr := store.historyAppliedAt(row)
		if nameErr != nil || checksumErr != nil || batchErr != nil || appliedAtErr != nil {
			return nil, fmt.Errorf("%w: 第 %d 条迁移历史字段非法", ErrMigrationDrift, index+1)
		}
		history = append(history, History{Name: name, Checksum: checksum, Batch: batch, AppliedAt: appliedAt})
	}
	if store.dialect != "sqlite" {
		// 没有物理插入次序的方言用迁移名称打破完整时间的平局。
		slices.SortFunc(history, func(a, b History) int { return compareMigrationNames(a.Name, b.Name) })
	}
	orderAppliedHistory(history)
	return history, nil
}

func (store *DatabaseStore) historyAppliedAt(row map[string]any) (string, error) {
	if unknown := migrationRowValue(row, "unknown_applied_at"); unknown != nil {
		return migrationOptionalText(unknown)
	}
	value := migrationRowValue(row, "applied_at")
	if at, ok := value.(time.Time); ok && at.IsZero() {
		switch store.dialect {
		case "sqlite":
			// 驱动把无法解析的 DATETIME 文本也解码为零时间。仅在这里重读原文，整数仍沿用驱动解码。
			if raw, ok := migrationRowValue(row, "stored_time").(string); ok {
				source := strings.TrimSuffix(raw, "Z")
				if parsed, ok := parseHistoryAppliedAt(source); ok {
					return parsed.UTC().Format(time.RFC3339Nano), nil
				}
				for _, layout := range []string{time.DateOnly, "2006-01-02 15:04", "2006-01-02T15:04"} {
					if parsed, err := time.Parse(layout, source); err == nil {
						return parsed.UTC().Format(time.RFC3339Nano), nil
					}
				}
				return raw, nil
			}
		}
	}
	switch text := value.(type) {
	case nil:
		return "", nil
	case string:
		return text, nil
	case []byte:
		return string(text), nil
	default:
		return migrationText(value)
	}
}

// Apply 在逐迁移事务中执行 Up，并仅在成功后写入历史。
func (store *DatabaseStore) Apply(ctx context.Context, current Migration, batch int64) error {
	if store == nil || store.database == nil || ctx == nil || isNilMigration(current) || batch <= 0 {
		return fmt.Errorf("%w: 应用迁移参数非法", ErrInvalidMigration)
	}
	if !store.locked() {
		return ErrMigrationLockRequired
	}
	if err := store.recordApplying(ctx, current, batch, JournalOperationApply); err != nil {
		return err
	}
	operationErr := store.applyMigration(ctx, current, batch)
	if operationErr == nil {
		return nil
	}
	// 整笔事务已经不可提交，不能再记录 failed journal 或重复返回同一个清理错误。
	if store.sqliteSavepointFailure() != nil {
		return operationErr
	}
	failureCode := migrationFailureOperation
	if errors.Is(operationErr, ErrMigrationLockLost) {
		failureCode = migrationFailureFinalization
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), migrationCleanupTimeout)
	defer cancel()
	return errors.Join(operationErr, store.recordFailed(cleanupCtx, current.Name(), failureCode))
}

// Revert 在逐迁移事务中执行 Down，并仅在成功后删除历史。
func (store *DatabaseStore) Revert(ctx context.Context, current Migration) error {
	if store == nil || store.database == nil || ctx == nil || isNilMigration(current) {
		return fmt.Errorf("%w: 回滚迁移参数非法", ErrInvalidMigration)
	}
	if !store.locked() {
		return ErrMigrationLockRequired
	}
	history, err := store.historyByName(ctx, current.Name())
	if err != nil {
		return err
	}
	if history.Checksum != current.Checksum() {
		return fmt.Errorf("%w: %s", ErrMigrationDrift, current.Name())
	}
	if err := validateReversibleMigration(current); err != nil {
		return err
	}
	if err := store.recordApplying(ctx, current, history.Batch, JournalOperationRevert); err != nil {
		return err
	}
	operationErr := store.revertMigration(ctx, current)
	if operationErr == nil {
		return nil
	}
	if store.sqliteSavepointFailure() != nil {
		return operationErr
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), migrationCleanupTimeout)
	defer cancel()
	return errors.Join(operationErr, store.recordFailed(cleanupCtx, current.Name(), migrationFailureOperation))
}

func (store *DatabaseStore) activeExecutor() Executor {
	if store.executor != nil {
		return store.executor
	}
	return store.database
}

func (store *DatabaseStore) locked() bool {
	return store != nil && store.session != nil && store.fencingToken > 0
}

func migrationText(value interface{}) (string, error) {
	switch typed := value.(type) {
	case string:
		if typed == "" {
			return "", ErrMigrationDrift
		}
		return typed, nil
	case []byte:
		if len(typed) == 0 {
			return "", ErrMigrationDrift
		}
		return string(typed), nil
	case time.Time:
		return typed.UTC().Format(time.RFC3339Nano), nil
	default:
		if value == nil {
			return "", ErrMigrationDrift
		}
		text := fmt.Sprint(value)
		if text == "" {
			return "", ErrMigrationDrift
		}
		return text, nil
	}
}

func migrationRowValue(row map[string]interface{}, column string) interface{} {
	if value, exists := row[column]; exists {
		return value
	}
	for name, value := range row {
		if strings.EqualFold(strings.TrimSpace(name), column) {
			return value
		}
	}
	return nil
}

func migrationInt64(value interface{}) (int64, error) {
	if value == nil {
		return 0, ErrMigrationDrift
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return reflected.Int(), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		unsigned := reflected.Uint()
		if unsigned > uint64(math.MaxInt64) {
			return 0, ErrMigrationDrift
		}
		return int64(unsigned), nil
	case reflect.Float32, reflect.Float64:
		value := reflected.Float()
		if math.IsNaN(value) || math.IsInf(value, 0) || math.Trunc(value) != value || value < math.MinInt64 || value >= float64(math.MaxInt64) {
			return 0, ErrMigrationDrift
		}
		return int64(value), nil
	case reflect.String:
		return strconv.ParseInt(reflected.String(), 10, 64)
	case reflect.Slice:
		if bytes, ok := value.([]byte); ok {
			return strconv.ParseInt(string(bytes), 10, 64)
		}
	}
	return 0, ErrMigrationDrift
}
