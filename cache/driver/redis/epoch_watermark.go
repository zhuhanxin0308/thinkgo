package redis

import (
	"context"
	"errors"
	"github.com/zhuhanxin0308/thinkgo/v3/cache/contract"
	"strconv"
)

// Compare positive decimal integers bytewise. Lua numbers cannot hold all
// signed Redis counter values exactly.
const redisEpochDecimalComparison = `
local function before(a,b)
	return string.len(a) < string.len(b) or (string.len(a) == string.len(b) and a < b)
end
`

const redisPublishEpochInvalidationScript = redisCheckEpochPermission + redisEpochDecimalComparison + `
if #KEYS == 3 and redis.call("GET", KEYS[3]) ~= ARGV[3] then return -1 end
local count=tonumber(redis.call("HGET",KEYS[1],"exact-count"))
local bytes=tonumber(redis.call("HGET",KEYS[1],"exact-bytes"))
if not count or not bytes or count<0 or bytes<0 then return 0 end
local maxCount,maxBytes,maxField,fixed=tonumber(ARGV[4]),tonumber(ARGV[5]),tonumber(ARGV[6]),tonumber(ARGV[7])
local seen={}
local changed={}
for i=8,#ARGV do
	local field="exact:"..ARGV[i]
	if string.len(field)>maxField then return -3 end
	if not seen[field] then
		seen[field]=true
		local old=redis.call("HGET",KEYS[1],field)
		if not old then count=count+1; bytes=bytes+string.len(field)+fixed end
		if count>maxCount or bytes>maxBytes then return -3 end
		if not old or before(old,ARGV[2]) then changed[#changed+1]=field end
	end
end
if #changed==0 then return 1 end
if redis.acl_check_cmd and
	(not redis.acl_check_cmd("HSET",KEYS[1],"exact-count",count,"exact-bytes",bytes) or
	 not redis.acl_check_cmd("HINCRBY",KEYS[1],"invalidation-revision",1)) then
	return redis.error_reply("Redis epoch exact admission ACL denied")
end
redis.call("HINCRBY",KEYS[1],"invalidation-revision",1)
redis.call("HSET",KEYS[1],"exact-count",count,"exact-bytes",bytes)
for _,field in ipairs(changed) do redis.call("HSET",KEYS[1],field,ARGV[2]) end
return 1
`

const redisReadEpochInvalidationScript = `
if redis.call("HGET", KEYS[1], "epoch") ~= ARGV[1] then return 0 end
local result={}
for i=2,#ARGV do result[i-1]=redis.call("HGET",KEYS[1],"exact:"..ARGV[i]) end
return result
`

// PublishEpochKeyInvalidation uses independent exact fields instead of the
// fixed legacy buckets. The exact records and generation live in one
// evictable unit with the epoch; Redis cannot evict a single exact field.
func (c *Redis) PublishEpochKeyInvalidation(parent context.Context, keys []string, generation uint64, lockKey, owner string) (used bool, resultErr error) {
	defer func() { resultErr = c.cacheLeaseError(parent, resultErr) }()
	op, scoped := c.epochOperation(parent)
	if !scoped {
		return false, nil
	}
	if !op.permission.available() {
		return true, ErrRedisWritePermissionLost
	}
	if len(keys) > maxEpochExactRecords {
		return true, contract.ErrCacheInvalidationCapacity
	}
	if generation == 0 {
		return true, ErrInvalidCounterStep
	}
	ctx, cancel := c.contextWithParent(parent)
	defer cancel()
	args := make([]any, 0, len(keys)+7)
	wireKeys := op.permission.keys()
	if owner != "" {
		wireKeys = append(wireKeys, op.view.lockKey(lockKey))
	} else if len(op.tagGuard) == 2 {
		wireKeys = append(wireKeys, op.tagGuard[0])
		owner = op.tagGuard[1]
	}
	args = append(args, op.view.id, strconv.FormatUint(generation, 10), owner, maxEpochExactRecords, maxEpochExactBytes, maxEpochExactFieldBytes, epochExactFixedCharge)
	for _, key := range keys {
		args = append(args, key)
	}
	err := redisEpochPermissionResult(c.client.Eval(ctx, redisPublishEpochInvalidationScript, wireKeys, args...))
	if errors.Is(err, errRedisLeaseChanged) {
		err = ErrRedisWritePermissionLost
	}
	return true, err
}

func (c *Redis) ReadEpochKeyInvalidation(parent context.Context, keys []string) (result []uint64, used bool, resultErr error) {
	defer func() { resultErr = c.cacheLeaseError(parent, resultErr) }()
	op, scoped := c.epochOperation(parent)
	if !scoped {
		return nil, false, nil
	}
	ctx, cancel := c.contextWithParent(parent)
	defer cancel()
	args := make([]any, 0, len(keys)+1)
	args = append(args, op.view.id)
	for _, key := range keys {
		args = append(args, key)
	}
	raw, err := c.client.Eval(ctx, redisReadEpochInvalidationScript, []string{op.view.anchor}, args...).Result()
	if err != nil {
		return nil, true, err
	}
	values, ok := raw.([]any)
	if !ok || len(values) != len(keys) {
		return nil, true, ErrRedisWritePermissionLost
	}
	watermarks := make([]uint64, len(keys))
	for i, raw := range values {
		if raw == nil {
			continue
		}
		s, ok := raw.(string)
		if !ok {
			return nil, true, errors.New("Redis 精确失效代际格式非法")
		}
		value, err := strconv.ParseUint(s, 10, 64)
		if err != nil || value == 0 {
			return nil, true, errors.New("Redis 精确失效代际格式非法")
		}
		watermarks[i] = value
	}
	return watermarks, true, nil
}
