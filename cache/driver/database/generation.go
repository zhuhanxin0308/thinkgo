package database

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/cachekey"
)

const (
	dbGenerationKey           = "__thinkgo_db_generation__"
	dbDataStoragePrefix       = "__thinkgo_db_data__:"
	dbGenerationWidth         = 19
	dbInitialGeneration int64 = 1
	dbCompareAttempts         = 128
	dbCompareWait             = 2 * time.Second
)

// currentGeneration 读取共享代号，所有进程均从数据库确认，不缓存可变代号。
func (c *DB) currentGeneration() (int64, error) {
	if c == nil || c.conn == nil {
		return 0, ErrInvalidCacheDatabase
	}
	table := db.NewDB(c.conn).Table(c.table)
	query := table.Where("key", dbGenerationKey)
	row, err := query.Find()
	if err != nil {
		return 0, err
	}
	if row == nil {
		data := map[string]interface{}{
			"key": dbGenerationKey, "value": strconv.FormatInt(dbInitialGeneration, 10), "expiry": int64(0),
		}
		insertErr := requireCacheMutation(table.Insert(data))
		if insertErr == nil {
			return dbInitialGeneration, nil
		}
		row, err = query.Find()
		if err != nil || row == nil {
			return 0, errors.Join(insertErr, err)
		}
	}
	encoded, err := databaseCacheBytes(row["value"])
	if err != nil {
		return 0, err
	}
	generation, err := strconv.ParseInt(string(encoded), 10, 64)
	if err != nil || generation < dbInitialGeneration || strconv.FormatInt(generation, 10) != string(encoded) {
		return 0, fmt.Errorf("%w: 缓存代号非法", ErrCorruptCacheEntry)
	}
	return generation, nil
}

func generationPrefix(generation int64) string {
	return fmt.Sprintf("%s%0*d:", dbDataStoragePrefix, dbGenerationWidth, generation)
}

func (c *DB) storageKey(key string) (string, error) {
	// 只有完整的命名空间帧不计入业务键上限；物理摘要始终包含整条路径。
	size := len(key)
	if size > maxDBCacheKeyBytes {
		if logical, ok := cachekey.LogicalKey(key); ok {
			size = len(logical)
		}
	}
	if err := c.validateKeySize(size, maxDBCacheKeyBytes); err != nil {
		return "", err
	}
	generation, err := c.currentGeneration()
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(key))
	return generationPrefix(generation) + hex.EncodeToString(digest[:]), nil
}

// reclaimObsoleteWrite 在成功提交后确认代际，回收 Clear 完成后才落盘的旧代数据。
// 若 Clear 晚于本次检查，它必然能删除已提交行；若早于检查，则由本写入精确回收。
// 只点查共享代号并按主键删除本次物理键，不扫描数据表，也不触及租约或新代行。
func (c *DB) reclaimObsoleteWrite(physicalKey string) error {
	generation, err := c.currentGeneration()
	if err != nil {
		return fmt.Errorf("确认缓存写入代际失败: %w", err)
	}
	if physicalKey >= generationPrefix(generation) {
		return nil
	}
	_, err = db.NewDB(c.conn).Table(c.table).Where("key", physicalKey).Delete()
	if err != nil {
		return fmt.Errorf("回收缓存旧代写入失败: %w", err)
	}
	return nil
}

// compareValue 使用读取到的值进行原子比较更新，Oracle 的 CLOB 使用其明确的比较能力。
func (c *DB) compareValue(key string, encoded string) *db.Query {
	query := db.NewDB(c.conn).Table(c.table).Where("key", key)
	return c.whereEncodedValue(query, encoded)
}

// whereEncodedValue 按编码精确匹配原值，保留事务、上下文和主键谓词。
func (c *DB) whereEncodedValue(query *db.Query, encoded string) *db.Query {
	if connection, ok := c.conn.(*db.SQLConnection); ok && connection.Builder != nil {
		column := c.quoteIdentifier("value")
		switch connection.Builder.DialectName() {
		case "sqlite":
			return query.WhereRaw(column+" COLLATE BINARY = ?", encoded)
		case "postgres":
			return query.WhereRaw(column+` COLLATE "C" = ?`, encoded)
		case "mysql":
			// 列与连接可以采用不同字符集，先统一编码再比较字节，保留尾随空格。
			return query.WhereRaw("CAST(CONVERT("+column+" USING utf8mb4) AS BINARY) = CAST(CONVERT(? USING utf8mb4) AS BINARY)", encoded)
		case "sqlserver":
			// 统一为可变长 Unicode 编码，同时验证长度，避免等长填充掩盖差异。
			stored := "CAST(" + column + " AS NVARCHAR(MAX))"
			const bound = "CAST(? AS NVARCHAR(MAX))"
			return query.WhereRaw("CAST("+stored+" AS VARBINARY(MAX)) = CAST("+bound+" AS VARBINARY(MAX)) AND DATALENGTH("+stored+") = DATALENGTH("+bound+")", encoded, encoded)
		case "oracle":
			return query.WhereRaw("DBMS_LOB.COMPARE("+column+", TO_CLOB(?)) = 0", encoded)
		}
	}
	return query.Where("value", encoded)
}

// clearGeneration 的线性化点是代号的条件更新，普通写入只影响其开始时读取的那一代。
// 定宽十进制代号保证字典序等于数值序，清理旧代不会误删其他 Clear 创建的新代。
func (c *DB) clearGeneration() error {
	deadline := time.Now().Add(dbCompareWait)
	for attempt := 0; attempt < dbCompareAttempts && time.Now().Before(deadline); attempt++ {
		generation, err := c.currentGeneration()
		if err != nil {
			return err
		}
		if generation == math.MaxInt64 {
			return fmt.Errorf("%w: 缓存代号已耗尽", ErrCorruptCacheEntry)
		}
		next := generation + 1
		updated, err := c.compareValue(dbGenerationKey, strconv.FormatInt(generation, 10)).Update(map[string]interface{}{"value": strconv.FormatInt(next, 10)})
		if err != nil {
			return err
		}
		if updated == 0 {
			continue
		}
		_, err = db.NewDB(c.conn).Table(c.table).WhereLike("key", dbDataStoragePrefix+"%").Where("key", "<", generationPrefix(next)).Delete()
		return err
	}
	return ErrCacheLockBusy
}
