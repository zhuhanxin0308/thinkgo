package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db/internal/operationctx"
)

const (
	defaultDatabaseOperationTimeout = 30 * time.Second
	databaseErrorLogLevel           = "error"
	databaseSQLLogLevel             = "sql"
)

var (
	sqlSensitiveAssignmentPattern  = regexp.MustCompile(`(?i)\b(password|passwd|token|secret|authorization|api_key|refresh_token)\b\s*=\s*[^,\s)]+`)
	sqlSensitiveComparisonPattern  = regexp.MustCompile(`(?i)\b([a-z0-9_]*(password|passwd|token|secret|authorization|api_key|refresh_token)[a-z0-9_]*)\b\s*=\s*[^,\s)]+`)
	sqlSensitiveAssignmentReplacer = `${1} = [REDACTED]`
	sqlStatePattern                = regexp.MustCompile(`^[0-9A-Z]{5}$`)
)

type sqlStateCarrier interface {
	SQLState() string
}

// Logger 抽象数据库层所需的最小日志能力，避免与具体日志实现形成循环依赖。
type Logger interface {
	ErrorCtx(msg string, ctx map[string]interface{})
}

// QueryLogger 是可选的结构化 SQL 日志能力；未实现时数据库诊断保持静默。
type QueryLogger interface {
	SqlCtx(msg string, ctx map[string]interface{})
}

// DB 数据库连接管理器（全局单例，线程安全）。
// 只负责持有连接和全局配置，不持有任何查询状态。
// 对应 ThinkPHP 8 的 think\DbManager。
type DB struct {
	mu                 sync.RWMutex
	closed             bool
	connection         *managedConnection
	prefix             string
	logger             Logger
	queryLogging       bool
	autoTimestamp      bool
	createTimeField    string
	updateTimeField    string
	timestampValueType string
	location           *time.Location
	clock              func() time.Time
}

// NewDB 创建数据库管理器实例。
func NewDB(conn Connection) *DB {
	return &DB{
		connection:         newManagedConnection(conn),
		prefix:             "",
		autoTimestamp:      false,
		createTimeField:    "create_time",
		updateTimeField:    "update_time",
		timestampValueType: TimestampValueTypeUnix,
		location:           time.UTC,
		clock:              time.Now,
	}
}

// SetLocation 设置数据库业务时间使用的应用时区，不修改进程全局时区。
func (database *DB) SetLocation(location *time.Location) {
	if database == nil {
		return
	}
	if location == nil {
		location = time.UTC
	}
	database.mu.Lock()
	database.location = location
	managed := database.connection
	database.mu.Unlock()
	if managed != nil {
		if locationAware, ok := managed.connection.(LocationAwareConnection); ok {
			database.publishLocation(locationAware.SetLocation)
		} else if locationAware, ok := managed.connection.(interface{ SetLocation(*time.Location) }); ok {
			// 兼容只实现旧 SetLocation 方法的外部连接器。
			database.publishLocation(locationAware.SetLocation)
		}
	}
}

// Location 返回数据库业务时间使用的应用时区。
func (database *DB) Location() *time.Location {
	if database == nil {
		return time.UTC
	}
	database.mu.RLock()
	location := database.location
	database.mu.RUnlock()
	if location == nil {
		return time.UTC
	}
	return location
}

// Now 返回按数据库应用时区转换后的当前业务时间。
func (database *DB) Now() time.Time {
	if database == nil {
		return time.Now().UTC()
	}
	database.mu.RLock()
	location := database.location
	clock := database.clock
	database.mu.RUnlock()
	if location == nil {
		location = time.UTC
	}
	if clock == nil {
		clock = time.Now
	}
	return clock().In(location)
}

// DialectName 返回当前 SQL 连接使用的稳定方言名称；非 SQL 连接返回空字符串。
func (database *DB) DialectName() string {
	if database == nil {
		return ""
	}
	database.mu.RLock()
	managed := database.connection
	database.mu.RUnlock()
	if managed == nil {
		return ""
	}
	return connectionDialect(managed.connection)
}

// Connect 连接数据库（使用驱动注册表）。
func Connect(config Config) (*DB, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	config = config.clone()
	connector, err := GetConnector(config.Type)
	if err != nil {
		return nil, err
	}

	conn, err := connector.Connect(config)
	if err != nil {
		return nil, err
	}
	if isNilDatabaseDependency(conn) {
		return nil, ErrDatabaseUnavailable
	}

	database := NewDB(conn)
	database.prefix = config.Prefix
	database.autoTimestamp = config.AutoTimestamp
	if config.CreateTimeField != "" {
		database.createTimeField = config.CreateTimeField
	}
	if config.UpdateTimeField != "" {
		database.updateTimeField = config.UpdateTimeField
	}
	database.timestampValueType = normalizeTimestampValueType(config.TimestampValueType)
	database.queryLogging = config.Debug || config.TriggerSQL

	return database, nil
}

// normalizeTimestampValueType 统一收敛自动时间戳的值类型，避免非法配置扩散到执行阶段。
// 支持 unix/unix_milli/timestamp/datetime/date/native 六种时间戳类型。
func normalizeTimestampValueType(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case TimestampValueTypeUnix, "int":
		return TimestampValueTypeUnix
	case TimestampValueTypeUnixMilli:
		return TimestampValueTypeUnixMilli
	case TimestampValueTypeDateTime:
		return TimestampValueTypeDateTime
	case TimestampValueTypeTimestamp:
		return TimestampValueTypeTimestamp
	case TimestampValueTypeDate:
		return TimestampValueTypeDate
	case TimestampValueTypeNative:
		return TimestampValueTypeNative
	default:
		return TimestampValueTypeUnix
	}
}

func isSupportedTimestampValueType(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case TimestampValueTypeUnix, "int", TimestampValueTypeUnixMilli, TimestampValueTypeDateTime, TimestampValueTypeTimestamp, TimestampValueTypeDate, TimestampValueTypeNative:
		return true
	default:
		return false
	}
}

// defaultTimestampValue 根据框架配置生成字段缺失时应补齐的时间值。
// unix/unix_milli → int64 秒/毫秒；datetime/timestamp → 日期时间文本；date → 日期文本；native → time.Time。
func defaultTimestampValue(now time.Time, valueType string) interface{} {
	switch normalizeTimestampValueType(valueType) {
	case TimestampValueTypeUnixMilli:
		return now.UnixMilli()
	case TimestampValueTypeDateTime, TimestampValueTypeTimestamp:
		return now.Format(DefaultTimeFormat)
	case TimestampValueTypeDate:
		return now.Format(DefaultDateFormat)
	case TimestampValueTypeNative:
		return now
	default:
		return now.Unix()
	}
}

// defaultTimestampString 根据框架配置生成字符串类型字段应写入的时间值。
func defaultTimestampString(now time.Time, valueType string) string {
	switch normalizeTimestampValueType(valueType) {
	case TimestampValueTypeUnixMilli:
		return strconv.FormatInt(now.UnixMilli(), 10)
	case TimestampValueTypeDateTime, TimestampValueTypeTimestamp:
		return now.Format(DefaultTimeFormat)
	case TimestampValueTypeDate:
		return now.Format(DefaultDateFormat)
	case TimestampValueTypeNative:
		return now.Format(DefaultTimeFormat)
	default:
		return strconv.FormatInt(now.Unix(), 10)
	}
}

// setAutoTimestamp 按字段当前值类型与全局配置自动补齐时间戳，统一 Query/事务/Model 的时间写入策略。
func setAutoTimestamp(data map[string]interface{}, field string, now time.Time, valueType string) error {
	if data == nil || field == "" {
		return fmt.Errorf("%w: 时间戳字段为空", ErrInvalidDatabaseConfig)
	}
	unix := now.Unix()
	if normalizeTimestampValueType(valueType) == TimestampValueTypeUnixMilli {
		unix = now.UnixMilli()
	}
	if origValue, ok := data[field]; ok {
		value := origValue
		if rv := reflect.ValueOf(value); rv.IsValid() && rv.Kind() == reflect.Pointer {
			if rv.IsNil() {
				value = reflect.Zero(rv.Type().Elem()).Interface()
			} else {
				value = rv.Elem().Interface()
			}
		}
		switch typed := value.(type) {
		case int:
			if typed == 0 {
				if strconv.IntSize == 32 && (unix < -1<<31 || unix > 1<<31-1) {
					return ErrTimestampOverflow
				}
				data[field] = int(unix)
			}
		case int8:
			if typed == 0 {
				if unix < -1<<7 || unix > 1<<7-1 {
					return ErrTimestampOverflow
				}
				data[field] = int8(unix)
			}
		case int16:
			if typed == 0 {
				if unix < -1<<15 || unix > 1<<15-1 {
					return ErrTimestampOverflow
				}
				data[field] = int16(unix)
			}
		case int32:
			if typed == 0 {
				if unix < -1<<31 || unix > 1<<31-1 {
					return ErrTimestampOverflow
				}
				data[field] = int32(unix)
			}
		case int64:
			if typed == 0 {
				data[field] = unix
			}
		case uint:
			if typed == 0 {
				if unix < 0 || strconv.IntSize == 32 && uint64(unix) > 1<<32-1 {
					return ErrTimestampOverflow
				}
				data[field] = uint(unix)
			}
		case uint8:
			if typed == 0 {
				if unix < 0 || unix > 1<<8-1 {
					return ErrTimestampOverflow
				}
				data[field] = uint8(unix)
			}
		case uint16:
			if typed == 0 {
				if unix < 0 || unix > 1<<16-1 {
					return ErrTimestampOverflow
				}
				data[field] = uint16(unix)
			}
		case uint32:
			if typed == 0 {
				if unix < 0 || uint64(unix) > 1<<32-1 {
					return ErrTimestampOverflow
				}
				data[field] = uint32(unix)
			}
		case uint64:
			if typed == 0 {
				if unix < 0 {
					return ErrTimestampOverflow
				}
				data[field] = uint64(unix)
			}
		case string:
			if typed == "" {
				data[field] = defaultTimestampString(now, valueType)
			}
		case time.Time:
			if typed.IsZero() {
				data[field] = now
			}
		case sql.NullTime:
			if !typed.Valid || typed.Time.IsZero() {
				data[field] = now
			}
		case sql.NullInt64:
			if !typed.Valid {
				data[field] = unix
			}
		case sql.NullInt32:
			if !typed.Valid {
				if unix < -1<<31 || unix > 1<<31-1 {
					return ErrTimestampOverflow
				}
				data[field] = int32(unix)
			}
		case sql.NullInt16:
			if !typed.Valid {
				if unix < -1<<15 || unix > 1<<15-1 {
					return ErrTimestampOverflow
				}
				data[field] = int16(unix)
			}
		case sql.NullByte:
			if !typed.Valid {
				if unix < 0 || unix > 1<<8-1 {
					return ErrTimestampOverflow
				}
				data[field] = uint8(unix)
			}
		case sql.NullString:
			if !typed.Valid || typed.String == "" {
				data[field] = defaultTimestampString(now, valueType)
			}
		case nil:
			data[field] = defaultTimestampValue(now, valueType)
		default:
			reflected := reflect.ValueOf(origValue)
			if reflected.IsValid() && reflected.IsZero() {
				return fmt.Errorf("%w: 时间戳字段 %q 不支持零值类型 %T", ErrInvalidDatabaseConfig, field, origValue)
			}
		}
		return nil
	}
	data[field] = defaultTimestampValue(now, valueType)
	return nil
}

// Table 使用完整表名创建查询构建器（不自动拼接前缀）。
// 对应 ThinkPHP 的 Db::table('think_user')，传入的表名必须包含前缀。
func (db *DB) Table(name string) *Query {
	return newQuery(db, name, true)
}

// Name 使用短表名创建查询构建器（自动拼接配置的表前缀）。
// 对应 ThinkPHP 的 Db::name('user')，框架自动追加 prefix 配置。
func (db *DB) Name(name string) *Query {
	return newQuery(db, name)
}

// fullTableName 返回最终落库表名。
func (db *DB) fullTableName(name string) string {
	if db.prefix != "" {
		return db.prefix + name
	}
	return name
}

// ResolveTableName 对外暴露完整表名解析能力，便于原生 SQL 与 ORM 共用前缀规则。
func (db *DB) ResolveTableName(name string) string {
	return db.fullTableName(name)
}

// WithConnection lends the current connection only for the callback lifetime.
// The lease is released even when the callback panics.
func (db *DB) WithConnection(callback func(Connection) error) error {
	if callback == nil {
		return fmt.Errorf("%w: connection callback cannot be nil", ErrInvalidQuery)
	}
	connection, release, err := db.acquireConnection()
	if err != nil {
		return err
	}
	defer release()
	return callback(connection)
}

// SetLogger 设置数据库错误日志记录器。
func (db *DB) SetLogger(logger Logger) {
	if db == nil {
		return
	}
	db.mu.Lock()
	db.logger = logger
	db.mu.Unlock()
}

// Close 关闭数据库连接。
func (db *DB) Close() error {
	return db.CloseContext(context.Background())
}

// CloseContext 关闭数据库包装器，并在等待在途租约时遵守调用方上下文。
func (db *DB) CloseContext(ctx context.Context) error {
	if db == nil {
		return nil
	}
	if ctx == nil {
		return ErrInvalidDatabaseContext
	}
	connection := db.markClosed()
	if connection == nil || connection.managerOwned.Load() {
		return nil
	}
	return connection.closeContext(ctx, true)
}

// markClosed 只封闭当前 DB 包装器，物理连接由 Manager 或最后的独立所有者关闭。
func (db *DB) markClosed() *managedConnection {
	if db == nil {
		return nil
	}
	db.mu.Lock()
	db.closed = true
	connection := db.connection
	db.mu.Unlock()
	return connection
}

// Query 执行原生 SQL 查询；传统驱动可继续使用 RawQueryable，
// 但只有 ContextualRawQueryable 能保证默认超时实际传到底层。
// 对应 ThinkPHP 的 Db::query()。
func (db *DB) Query(sql string, args ...interface{}) ([]map[string]interface{}, error) {
	ctx, cancel := databaseOperationContext(context.Background())
	defer cancel()
	return db.queryContext(ctx, true, sql, args...)
}

// QueryContext 使用显式上下文执行原生查询。
func (db *DB) QueryContext(ctx context.Context, sql string, args ...interface{}) ([]map[string]interface{}, error) {
	return db.queryContext(ctx, false, sql, args...)
}

// queryContext 只允许无上下文兼容入口回退到传统驱动；显式上下文必须完整传到底层。
func (db *DB) queryContext(ctx context.Context, allowLegacy bool, sql string, args ...interface{}) ([]map[string]interface{}, error) {
	if ctx == nil {
		return nil, db.reportError("query", fmt.Errorf("%w: 查询上下文不能为空", ErrInvalidQuery), nil)
	}
	checked, err := db.validateRawCall(sql, len(args))
	if err != nil {
		return nil, db.reportError("query", err, nil)
	}
	connection, release, stateErr := db.acquireConnection()
	if stateErr != nil {
		return nil, db.reportError("query", stateErr, nil)
	}
	defer release()
	dialect := connectionDialect(connection)
	if db.queryLoggingEnabled() {
		traceContext := map[string]interface{}{
			"sql":       redactSQLText(sql, dialect),
			"arg_count": len(args),
		}
		defer db.traceQueryOperation("query", traceContext)()
	}
	if raw, ok := connection.(ContextualRawQueryable); ok {
		var rows []map[string]interface{}
		var err error
		if native, ok := connection.(*SQLConnection); ok && checked.matches(native, dialect) {
			rows, err = native.queryValidated(ctx, sql, args...)
		} else {
			rows, err = raw.QueryContext(ctx, sql, args...)
		}
		if err != nil {
			return nil, db.reportRawError("query", err, sql, args, dialect)
		}
		if err := validateMaterializedRows(rows); err != nil {
			return nil, db.reportError("query", err, nil)
		}
		return rows, nil
	}
	if raw, ok := connection.(RawQueryable); allowLegacy && ok {
		rows, err := raw.Query(sql, args...)
		if err != nil {
			return nil, db.reportRawError("query", err, sql, args, dialect)
		}
		if err := validateMaterializedRows(rows); err != nil {
			return nil, db.reportError("query", err, nil)
		}
		return rows, nil
	}

	return nil, db.reportRawError("query", fmt.Errorf("%w: 当前连接不支持可取消的原生查询", ErrUnsupportedFeature), sql, args, dialect)
}

// Execute 执行原生 SQL 命令；传统驱动可继续使用 RawQueryable，
// 但只有 ContextualRawQueryable 能保证默认超时实际传到底层。
// 对应 ThinkPHP 的 Db::execute()。
func (db *DB) Execute(sql string, args ...interface{}) (int64, error) {
	ctx, cancel := databaseOperationContext(context.Background())
	defer cancel()
	return db.executeContext(ctx, true, sql, args...)
}

// ExecuteContext 使用显式上下文执行原生命令。
func (db *DB) ExecuteContext(ctx context.Context, sql string, args ...interface{}) (int64, error) {
	return db.executeContext(ctx, false, sql, args...)
}

// executeContext 只允许无上下文兼容入口回退到传统驱动；显式上下文必须完整传到底层。
func (db *DB) executeContext(ctx context.Context, allowLegacy bool, sql string, args ...interface{}) (int64, error) {
	if ctx == nil {
		return 0, db.reportError("execute", fmt.Errorf("%w: 执行上下文不能为空", ErrInvalidQuery), nil)
	}
	checked, err := db.validateRawCall(sql, len(args))
	if err != nil {
		return 0, db.reportError("execute", err, nil)
	}
	connection, release, stateErr := db.acquireConnection()
	if stateErr != nil {
		return 0, db.reportError("execute", stateErr, nil)
	}
	defer release()
	dialect := connectionDialect(connection)
	if db.queryLoggingEnabled() {
		traceContext := map[string]interface{}{
			"sql":       redactSQLText(sql, dialect),
			"arg_count": len(args),
		}
		defer db.traceQueryOperation("execute", traceContext)()
	}
	if raw, ok := connection.(ContextualRawQueryable); ok {
		var affected int64
		var err error
		if native, ok := connection.(*SQLConnection); ok && checked.matches(native, dialect) {
			affected, err = native.executeValidated(ctx, sql, args...)
		} else {
			affected, err = raw.ExecuteContext(ctx, sql, args...)
		}
		if err != nil {
			return 0, db.reportRawError("execute", err, sql, args, dialect)
		}
		return affected, nil
	}
	if raw, ok := connection.(RawQueryable); allowLegacy && ok {
		affected, err := raw.Execute(sql, args...)
		if err != nil {
			return 0, db.reportRawError("execute", err, sql, args, dialect)
		}
		return affected, nil
	}

	return 0, db.reportRawError("execute", fmt.Errorf("%w: 当前连接不支持可取消的原生命令", ErrUnsupportedFeature), sql, args, dialect)
}

type rawSQLValidation struct {
	connection *SQLConnection
	builder    Builder
	dialect    string
}

func (v rawSQLValidation) matches(native *SQLConnection, dialect string) bool {
	return native == v.connection && dialect == v.dialect && v.builder != nil &&
		reflect.ValueOf(v.builder).Comparable() && v.builder == native.Builder
}

// 保留先校验、再取租约的错误顺序；预检仅对同一个内建连接、方言及构建器有效。
func (db *DB) validateRawCall(statement string, argCount int) (rawSQLValidation, error) {
	v := rawSQLValidation{connection: databaseSQLConnection(db)}
	if v.connection != nil {
		v.builder = v.connection.Builder
	}
	v.dialect = sqlBuilderDialect(v.builder)
	if err := validateRawStatement(statement, argCount, v.dialect); err != nil {
		return v, err
	}
	return v, validateBindParameterBudget(v.builder, argCount)
}

// databaseOperationContext 为未显式设置截止时间的原生 SQL 操作提供默认超时。
func databaseOperationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return operationctx.WithFrameworkDefault(ctx, defaultDatabaseOperationTimeout)
}

// redactArgCount 把参数列表降级为数量描述，避免把绑定值（可能含敏感数据）写入日志。
func redactArgCount(args []interface{}) string {
	return fmt.Sprintf("%d args (redacted)", len(args))
}

func redactSQLText(sqlText string, dialect string) string {
	if sqlText == "" {
		return ""
	}
	redacted := redactSQLLiteralsAndComments(sqlText, dialect)
	redacted = sqlSensitiveAssignmentPattern.ReplaceAllString(redacted, sqlSensitiveAssignmentReplacer)
	redacted = sqlSensitiveComparisonPattern.ReplaceAllString(redacted, sqlSensitiveAssignmentReplacer)
	return redacted
}

func connectionDialect(connection Connection) string {
	sqlConnection, ok := connection.(*SQLConnection)
	if !ok || sqlConnection == nil || isNilDatabaseDependency(sqlConnection.Builder) {
		return ""
	}
	return sqlConnection.Builder.DialectName()
}

func safeDatabaseErrorContext(err error) map[string]interface{} {
	ctx := map[string]interface{}{
		"error_type": fmt.Sprintf("%T", err),
	}
	var state sqlStateCarrier
	if errors.As(err, &state) {
		sqlState := state.SQLState()
		if sqlStatePattern.MatchString(sqlState) {
			ctx["sql_state"] = sqlState
		}
	}
	return ctx
}

// reportError 统一记录数据库错误并保留原始错误返回给上层调用方。
func (db *DB) reportError(operation string, err error, ctx map[string]interface{}) error {
	if err == nil {
		return nil
	}
	return reportDatabaseError(db.errorLogger(), operation, err, ctx)
}

// errorLogger 返回已经通过级别检查的日志快照，不在数据库锁内调用扩展方法。
func (db *DB) errorLogger() Logger {
	if db == nil {
		return nil
	}
	db.mu.RLock()
	logger := db.logger
	db.mu.RUnlock()
	if !databaseLogLevelEnabled(logger, databaseErrorLogLevel) {
		return nil
	}
	return logger
}

// databaseLogLevelEnabled 仅探测可选过滤能力，未实现该能力的旧日志器保持原行为。
func databaseLogLevelEnabled(logger Logger, level string) bool {
	if logger == nil {
		return false
	}
	if filter, ok := logger.(interface{ IsLevelEnabled(string) bool }); ok {
		return filter.IsLevelEnabled(level)
	}
	return true
}

// reportRawError 在确认日志会被接收后才脱敏 SQL 和格式化参数数量。
func (db *DB) reportRawError(operation string, err error, statement string, args []interface{}, dialect string) error {
	if err == nil {
		return nil
	}
	logger := db.errorLogger()
	if logger == nil {
		return err
	}
	return reportDatabaseError(logger, operation, err, map[string]interface{}{
		"sql": redactSQLText(statement, dialect), "args": redactArgCount(args),
	})
}

// reportDatabaseError 复用已检查的日志快照，防止上下文构造期间的日志替换改变本次接收者。
func reportDatabaseError(logger Logger, operation string, err error, ctx map[string]interface{}) error {
	if logger != nil {
		logCtx := map[string]interface{}{
			"component": "db",
			"operation": operation,
		}
		for key, value := range ctx {
			logCtx[key] = value
		}
		for key, value := range safeDatabaseErrorContext(err) {
			logCtx[key] = value
		}
		logger.ErrorCtx("database operation failed", logCtx)
	}

	return err
}

// traceQueryOperation 在真实数据库操作周围建立耗时边界；关闭诊断时仅返回空函数。
func (db *DB) traceQueryOperation(operation string, ctx map[string]interface{}) func() {
	if !db.queryLoggingEnabled() {
		return func() {}
	}
	startedAt := time.Now()
	return func() {
		db.reportQuery(operation, time.Since(startedAt), ctx)
	}
}

// queryLoggingEnabled 在构造诊断上下文前读取开关，避免关闭诊断时产生脱敏和 map 分配。
func (db *DB) queryLoggingEnabled() bool {
	return db.queryLogger() != nil
}

// queryLogger 同时检查诊断配置、SQL 输出能力和级别；这些条件只影响日志，不影响查询执行。
func (db *DB) queryLogger() QueryLogger {
	if db == nil {
		return nil
	}
	db.mu.RLock()
	enabled := db.queryLogging
	logger := db.logger
	db.mu.RUnlock()
	queryLogger, ok := logger.(QueryLogger)
	if !enabled || !ok || !databaseLogLevelEnabled(logger, databaseSQLLogLevel) {
		return nil
	}
	return queryLogger
}

// reportQuery 只记录脱敏后的查询形状和耗时，不记录任何绑定值。
func (db *DB) reportQuery(operation string, duration time.Duration, ctx map[string]interface{}) {
	queryLogger := db.queryLogger()
	if queryLogger == nil {
		return
	}
	logContext := map[string]interface{}{
		"component":   "db",
		"operation":   operation,
		"duration_us": duration.Microseconds(),
	}
	for key, value := range ctx {
		logContext[key] = value
	}
	queryLogger.SqlCtx("database operation", logContext)
}

// acquireConnection 为一次数据库操作登记独立生命周期租约，
// 状态读锁仅覆盖校验和计数登记，Close 会等待全部租约释放后再关闭底层连接。
func (db *DB) acquireConnection() (Connection, func(), error) {
	if db == nil {
		return nil, nil, ErrDatabaseUnavailable
	}
	db.mu.RLock()
	if db.closed {
		db.mu.RUnlock()
		return nil, nil, ErrDatabaseClosed
	}
	if db.connection == nil || isNilDatabaseDependency(db.connection.connection) {
		db.mu.RUnlock()
		return nil, nil, ErrDatabaseUnavailable
	}
	connection := db.connection.connection
	managed := db.connection
	if !managed.addLease() {
		db.mu.RUnlock()
		return nil, nil, ErrDatabaseClosed
	}
	db.mu.RUnlock()

	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(managed.releaseLease)
	}
	return connection, release, nil
}

func (db *DB) managedConnectionHandle() (*managedConnection, error) {
	if db == nil {
		return nil, ErrDatabaseUnavailable
	}
	db.mu.RLock()
	defer db.mu.RUnlock()
	if db.closed {
		return nil, ErrDatabaseClosed
	}
	if db.connection == nil || isNilDatabaseDependency(db.connection.connection) {
		return nil, ErrDatabaseUnavailable
	}
	return db.connection, nil
}

func (db *DB) attachManagedConnection(handle *managedConnection) error {
	if db == nil || handle == nil || isNilDatabaseDependency(handle.connection) {
		return ErrDatabaseUnavailable
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.closed {
		return ErrDatabaseClosed
	}
	// 与新租约准入和包装器关闭互斥，先归并已经借出的租约再发布新的所有者。
	if !handle.inheritLeases(db.connection, true) {
		return ErrDatabaseClosed
	}
	handle.managerOwned.Store(true)
	db.connection = handle
	return nil
}
