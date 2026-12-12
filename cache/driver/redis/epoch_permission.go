package redis

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/zhuhanxin0308/thinkgo/v3/cache/contract"
)

// Redis owns the epoch and the finite lifetime of each write permission. A
// client pins one view for the complete operation; it never reacquires with
// a different epoch during a commit, retry or rollback.
type redisEpochView struct {
	anchor string
	id     string
}

type redisEpochWritePermission struct {
	view    redisEpochView
	ticket  string
	revoked *atomic.Bool
}

func (p *redisEpochWritePermission) available() bool {
	return p != nil && (p.revoked == nil || !p.revoked.Load())
}

const (
	maxRedisWritePermissionTTL = time.Minute
	maxEpochPermissionReceipts = 4096
	maxEpochExactRecords       = 65536
	maxEpochExactBytes         = 32 << 20
	maxEpochExactFieldBytes    = 8192
	epochExactFixedCharge      = 128
)

var ErrRedisWritePermissionLost = fmt.Errorf("%w: Redis 写权限已过期或所属 store 代际已重置", contract.ErrCacheLockLost)

const redisPinEpochScript = `
local existing = redis.call("HGET", KEYS[1], "epoch")
if existing then
	if not redis.call("HGET", KEYS[1], "sequence") then return redis.error_reply("missing current epoch sequence") end
	return existing
end
if redis.call("EXISTS", KEYS[1]) ~= 0 then return redis.error_reply("missing epoch identity") end
redis.call("HSET", KEYS[1], "epoch", ARGV[1], "sequence", "0", "invalidation-revision", "0", "permit-count", "0", "exact-count", "0", "exact-bytes", "0")
return ARGV[1]
`

const redisIssueEpochPermissionScript = `
if redis.call("HGET", KEYS[1], "epoch") ~= ARGV[1] then return 0 end
if not redis.call("HGET", KEYS[1], "sequence") then return 0 end
if redis.call("EXISTS", KEYS[2]) ~= 0 then return 0 end
local limit=tonumber(ARGV[3])
local count=tonumber(redis.call("HGET",KEYS[1],"permit-count"))
if not count or count<0 then return 0 end
if count>=limit then return -4 end
local field="permit:"..KEYS[2]
if redis.acl_check_cmd and
	(not redis.acl_check_cmd("HSET",KEYS[1],field,"0","permit-count",count+1) or
	 not redis.acl_check_cmd("SET",KEYS[2],ARGV[1],"PX",ARGV[2])) then
	return redis.error_reply("Redis epoch permission ACL does not permit allocation")
end
redis.call("HINCRBY", KEYS[1], "sequence", 1)
local origin=redis.call("HGET", KEYS[1], "sequence")
-- Publish the origin before creating the live ticket. A retained registry
-- entry without a ticket is safe; an unregistered ticket would not be.
redis.call("HSET", KEYS[1], field, origin,"permit-count",count+1)
redis.call("SET", KEYS[2], ARGV[1], "PX", ARGV[2])
return 1
`

const redisCheckEpochPermission = `
if redis.call("HGET", KEYS[1], "epoch") ~= ARGV[1] then return 0 end
if redis.call("GET", KEYS[2]) ~= ARGV[1] then return 0 end
`

const redisRenewEpochPermissionScript = redisCheckEpochPermission + `
return redis.call("PEXPIRE", KEYS[2], ARGV[2])
`

const redisReleaseEpochPermissionScript = redisCheckEpochPermission + `
local field="permit:"..KEYS[2]
local count=tonumber(redis.call("HGET",KEYS[1],"permit-count"))
if not count or count<=0 or redis.call("HEXISTS",KEYS[1],field)==0 then return 0 end
if redis.acl_check_cmd and
	(not redis.acl_check_cmd("DEL",KEYS[2]) or
	 not redis.acl_check_cmd("HDEL",KEYS[1],field) or
	 not redis.acl_check_cmd("HINCRBY",KEYS[1],"permit-count",-1)) then
	return redis.error_reply("Redis epoch permission ACL does not permit retirement")
end
redis.call("DEL", KEYS[2])
redis.call("HDEL", KEYS[1], field)
redis.call("HINCRBY",KEYS[1],"permit-count",-1)
return 1
`

const redisReadEpochValueScript = `
if redis.call("HGET", KEYS[1], "epoch") ~= ARGV[1] then return 0 end
return redis.call("GET", KEYS[2])
`

// The lease is checked inside the same Redis command that changes the value.
// A WATCH transaction may queue this script to also check the version that
// the callback read; a separate GET before EXEC cannot fence expiry safely.
const redisCommitEpochValueScript = redisCheckEpochPermission + `
if ARGV[5] ~= "" and redis.call("HGET",KEYS[1],"invalidation-revision") ~= ARGV[5] then return -2 end
for i=4,#KEYS do if redis.call("GET",KEYS[i]) ~= ARGV[i+2] then return -1 end end
if ARGV[2] == "delete" then
	redis.call("DEL", KEYS[3])
elseif ARGV[2] == "absolute" then
	redis.call("SET", KEYS[3], ARGV[3], "PXAT", ARGV[4])
elseif ARGV[2] == "keep" then
	redis.call("SET", KEYS[3], ARGV[3], "KEEPTTL")
elseif ARGV[2] == "ttl" then
	redis.call("SET", KEYS[3], ARGV[3], "PX", ARGV[4])
else
	redis.call("SET", KEYS[3], ARGV[3])
end
return 1
`

func (c *Redis) epochAnchor(scope string) string {
	digest := sha256.Sum256([]byte(scope))
	return redisIsolatedRoot(c.prefix) + "e:" + hex.EncodeToString(digest[:])
}

func (c *Redis) pinStoreEpoch(parent context.Context, scope string) (redisEpochView, error) {
	if parent == nil {
		return redisEpochView{}, ErrInvalidRedisContext
	}
	if err := c.validateClient(); err != nil {
		return redisEpochView{}, err
	}
	ctx, cancel := c.contextWithParent(parent)
	defer cancel()
	anchor := c.epochAnchor(scope)
	id, err := c.client.Eval(ctx, redisPinEpochScript, []string{anchor}, newRedisEpochID()).Text()
	if err != nil {
		return redisEpochView{}, err
	}
	if len(id) != 32 {
		return redisEpochView{}, errors.New("Redis 缓存代际格式非法")
	}
	if _, err := hex.DecodeString(id); err != nil {
		return redisEpochView{}, errors.New("Redis 缓存代际格式非法")
	}
	return redisEpochView{anchor: anchor, id: id}, nil
}

func newRedisEpochID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

const redisAllocateEpochGenerationScript = redisCheckEpochPermission + `
if not redis.call("HGET", KEYS[1], "sequence") then return 0 end
redis.call("HINCRBY", KEYS[1], "sequence", 1)
-- Return decimal text, not a Lua double, so values above 2^53 remain exact.
return redis.call("HGET", KEYS[1], "sequence")
`

func (c *Redis) allocateEpochGeneration(ctx context.Context, p redisEpochWritePermission) (int64, error) {
	if !p.available() {
		return 0, ErrRedisWritePermissionLost
	}
	result, err := c.client.Eval(ctx, redisAllocateEpochGenerationScript, p.keys(), p.view.id).Result()
	if err != nil {
		return 0, err
	}
	decimal, ok := result.(string)
	if !ok {
		return 0, ErrRedisWritePermissionLost
	}
	return strconv.ParseInt(decimal, 10, 64)
}

func (v redisEpochView) dataKey(key string) string {
	return v.anchor + ":data:" + v.id + ":" + key
}

func (p redisEpochWritePermission) keys() []string {
	return []string{p.view.anchor, p.ticket}
}

func redisEpochPermissionMilliseconds(ttl time.Duration) (int64, error) {
	if ttl < time.Millisecond || ttl > maxRedisWritePermissionTTL {
		return 0, contract.ErrInvalidDriverTTL
	}
	return ttl.Milliseconds(), nil
}

func redisEpochPermissionResult(result *redis.Cmd) error {
	n, err := result.Int64()
	if err == nil {
		switch n {
		case 1:
			return nil
		case -1:
			return errRedisLeaseChanged
		case -2:
			return contract.ErrCacheInvalidationChanged
		case -3:
			return contract.ErrCacheInvalidationCapacity
		case -4:
			return contract.ErrCacheWritePermissionCapacity
		default:
			return ErrRedisWritePermissionLost
		}
	}
	return err
}

func (c *Redis) issueEpochWritePermission(parent context.Context, view redisEpochView, ttl time.Duration) (redisEpochWritePermission, error) {
	if parent == nil {
		return redisEpochWritePermission{}, ErrInvalidRedisContext
	}
	milliseconds, err := redisEpochPermissionMilliseconds(ttl)
	if err != nil {
		return redisEpochWritePermission{}, err
	}
	ctx, cancel := c.contextWithParent(parent)
	defer cancel()
	p := redisEpochWritePermission{view: view, ticket: view.anchor + ":ticket:" + view.id + ":" + newRedisEpochID(), revoked: &atomic.Bool{}}
	err = redisEpochPermissionResult(c.client.Eval(ctx, redisIssueEpochPermissionScript, p.keys(), view.id, milliseconds, maxEpochPermissionReceipts))
	if err != nil {
		return redisEpochWritePermission{}, err
	}
	return p, nil
}

func (c *Redis) renewEpochWritePermission(parent context.Context, p redisEpochWritePermission, ttl time.Duration) error {
	if parent == nil {
		return ErrInvalidRedisContext
	}
	milliseconds, err := redisEpochPermissionMilliseconds(ttl)
	if err != nil {
		return err
	}
	ctx, cancel := c.contextWithParent(parent)
	defer cancel()
	return redisEpochPermissionResult(c.client.Eval(ctx, redisRenewEpochPermissionScript, p.keys(), p.view.id, milliseconds))
}

func (c *Redis) releaseEpochWritePermission(parent context.Context, p redisEpochWritePermission) error {
	if parent == nil {
		return ErrInvalidRedisContext
	}
	ctx, cancel := c.contextWithParent(parent)
	defer cancel()
	return redisEpochPermissionResult(c.client.Eval(ctx, redisReleaseEpochPermissionScript, p.keys(), p.view.id))
}

func (c *Redis) readEpochValue(parent context.Context, view redisEpochView, key string) (value any, found bool, err error) {
	if parent == nil {
		return nil, false, ErrInvalidRedisContext
	}
	ctx, cancel := c.contextWithParent(parent)
	defer cancel()
	result, err := c.client.Eval(ctx, redisReadEpochValueScript, []string{view.anchor, view.dataKey(key)}, view.id).Result()
	switch {
	case errors.Is(err, redis.Nil):
		return nil, false, nil
	case err != nil:
		return nil, false, err
	}
	raw, ok := result.(string)
	if !ok {
		return nil, false, ErrRedisWritePermissionLost
	}
	value, err = decodeRedisJSON([]byte(raw))
	return value, err == nil, err
}

// queueEpochValue queues a single guarded mutation with Redis's normal TTL
// semantics, including the original absolute expiration used by rollback.
// It is shared by direct commits and WATCH-based per-key updates.
func queueEpochValue(ctx context.Context, target redis.Scripter, p redisEpochWritePermission, key string, encoded []byte, remove, keep bool, ttl time.Duration, expiry *time.Time, guard ...string) *redis.Cmd {
	return queueGuardedEpochValue(ctx, target, p, key, encoded, remove, keep, ttl, expiry, "", guard...)
}

func queueGuardedEpochValue(ctx context.Context, target redis.Scripter, p redisEpochWritePermission, key string, encoded []byte, remove, keep bool, ttl time.Duration, expiry *time.Time, invalidationRevision string, guard ...string) *redis.Cmd {

	mode, millis := "set", int64(0)
	switch {
	case remove:
		mode = "delete"
	case expiry != nil && !expiry.IsZero():
		mode, millis = "absolute", expiry.UnixMilli()
	case keep:
		mode = "keep"
	case expiry == nil && ttl > 0:
		mode, millis = "ttl", max(1, ttl.Milliseconds())
	}
	keys := []string{p.view.anchor, p.ticket, p.view.dataKey(key)}
	args := []any{p.view.id, mode, encoded, millis, invalidationRevision}
	for i := 0; i+1 < len(guard); i += 2 {
		keys = append(keys, guard[i])
		args = append(args, guard[i+1])
	}
	return target.Eval(ctx, redisCommitEpochValueScript, keys, args...)
}
