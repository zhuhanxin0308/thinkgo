package redis

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// The narrow experimental path is selected only by an operation carrying
// an epoch. Existing Redis layouts and direct raw driver calls are unchanged.
type redisEpochRoute struct {
	lease     *redisEpochWritePermission
	anchor    string
	epoch     string
	physical  string
	field     string
	logical   string
	revision  string
	storeLock []string
}

func (c *Redis) epochRoute(ctx context.Context, key string) *redisEpochRoute {
	op, scoped := c.epochOperation(ctx)
	if !scoped {
		return nil
	}
	route := &redisEpochRoute{lease: op.permission, anchor: op.view.anchor, epoch: op.view.id, physical: op.view.dataKey(key), logical: key, revision: op.invalidationRevision, storeLock: op.tagGuard}
	if strings.HasPrefix(key, cacheFenceMetadataPrefix) {
		route.field = "control:" + key
		route.physical = op.view.anchor
	}
	return route
}

const redisReadEpochControlScript = `
if redis.call("HGET", KEYS[1], "epoch") ~= ARGV[1] then return 0 end
return redis.call("HGET", KEYS[1], ARGV[2])
`

const redisCommitEpochControlScript = redisCheckEpochPermission + `
for i=3,#KEYS do if redis.call("GET",KEYS[i]) ~= ARGV[i+3] then return -1 end end
if ARGV[5] == "1" then redis.call("HINCRBY",KEYS[1],"invalidation-revision",1) end
if ARGV[2] == "1" then
	redis.call("HDEL", KEYS[1], ARGV[3])
else
	redis.call("HSET", KEYS[1], ARGV[3], ARGV[4])
end
return 1
`

func (route *redisEpochRoute) readCommand(ctx context.Context, client redis.Scripter) *redis.Cmd {
	switch {
	case route.field != "" && route.lease != nil:
		const guardedControlRead = redisCheckEpochPermission + `return redis.call("HGET",KEYS[1],ARGV[2])`
		return client.Eval(ctx, guardedControlRead, route.lease.keys(), route.epoch, route.field)
	case route.field != "":
		return client.Eval(ctx, redisReadEpochControlScript, []string{route.anchor}, route.epoch, route.field)
	case route.lease != nil:
		const guardedDataRead = redisCheckEpochPermission + `return redis.call("GET",KEYS[3])`
		return client.Eval(ctx, guardedDataRead, append(route.lease.keys(), route.physical), route.epoch)
	default:
		return client.Eval(ctx, redisReadEpochValueScript, []string{route.anchor, route.physical}, route.epoch)
	}
}
func readRedisEpochReply(result *redis.Cmd) ([]byte, error) {
	raw, err := result.Result()
	if err != nil {
		return nil, err
	}
	if s, ok := raw.(string); ok {
		return []byte(s), nil
	}
	return nil, ErrRedisWritePermissionLost
}
func (route *redisEpochRoute) read(ctx context.Context, client redis.Scripter) ([]byte, error) {
	if route.lease != nil && !route.lease.available() {
		return nil, ErrRedisWritePermissionLost
	}
	return readRedisEpochReply(route.readCommand(ctx, client))
}

func (route *redisEpochRoute) commit(ctx context.Context, tx *redis.Tx, encoded []byte, remove, keep bool, ttl time.Duration, expiry *time.Time, guard ...string) error {
	if !route.lease.available() {
		return ErrRedisWritePermissionLost
	}
	var result *redis.Cmd
	_, err := tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		var err error
		result, err = route.queue(ctx, pipe, encoded, remove, keep, ttl, expiry, guard...)
		return err
	})
	if err != nil {
		return err
	}
	err = redisEpochPermissionResult(result)
	if errors.Is(err, errRedisLeaseChanged) && len(guard) == 0 {
		return ErrRedisWritePermissionLost
	}
	return err
}

func (route *redisEpochRoute) queue(ctx context.Context, pipe redis.Scripter, encoded []byte, remove, keep bool, ttl time.Duration, expiry *time.Time, guard ...string) (*redis.Cmd, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if !route.lease.available() {
		return nil, ErrRedisWritePermissionLost
	}
	if len(route.storeLock) > 0 {
		both := make([]string, 0, len(guard)+len(route.storeLock))
		guard = append(append(both, guard...), route.storeLock...)
	}
	if route.field != "" {
		if expiry != nil || ttl > 0 {
			return nil, ErrInvalidDriverTTL
		}
		invalidation := strings.HasSuffix(route.logical, ":invalidation") || strings.HasSuffix(route.logical, ":prefixes")
		keys := route.lease.keys()
		args := []any{route.epoch, remove, route.field, encoded, invalidation}
		for i := 0; i+1 < len(guard); i += 2 {
			keys = append(keys, guard[i])
			args = append(args, guard[i+1])
		}
		return pipe.Eval(ctx, redisCommitEpochControlScript, keys, args...), nil
	}
	return queueGuardedEpochValue(ctx, pipe, *route.lease, route.logical, encoded, remove, keep, ttl, expiry, route.revision, guard...), nil
}

func (route *redisEpochRoute) readExpiry(ctx context.Context, tx *redis.Tx, key string) (time.Time, bool, error) {
	if route != nil && route.field != "" {
		return time.Time{}, true, nil
	}
	expiry, err := tx.Do(ctx, "PEXPIRETIME", key).Int64()
	if err != nil {
		return time.Time{}, false, err
	}
	switch expiry {
	case redisExpiryMissing:
		return time.Time{}, false, nil
	case redisExpiryPermanent:
		return time.Time{}, true, nil
	default:
		return time.UnixMilli(expiry), true, nil
	}
}

func readRedisAtomicValue(ctx context.Context, tx *redis.Tx, physical string, route *redisEpochRoute) ([]byte, bool, error) {
	var value []byte
	var err error
	if route == nil {
		value, err = tx.Get(ctx, physical).Bytes()
	} else {
		value, err = route.read(ctx, tx)
	}
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	return value, err == nil, err
}

// Normal writes put generation immediately after the marker; rollback marshals
// a decoded map whose optional encoding sorts before generation. Inspect
// only the bounded header through the following field name, not the entire
// envelope. The receipt stays textual to preserve full uint64 precision.
const redisVerifyEpochVersions = `
if redis.call("HGET",KEYS[1],"epoch") ~= ARGV[1] then return 0 end
local marker='{"__thinkgo_cache_envelope":"thinkgo-cache-value-v1",'
local maxHeader=#marker+#'"encoding":"integer:json-number-wide","generation":"18446744073709551615","origin":'
local function preciseIntegerEncoding(encoding)
	return encoding == "integer:int" or encoding == "integer:int64"
	    or encoding == "integer:uint" or encoding == "integer:uint64"
	    or encoding == "integer:json-number" or encoding == "integer:json-number-wide"
end
local matches={}
for i=2,#KEYS do
	local header=redis.call("GETRANGE",KEYS[i],0,maxHeader-1)
	local ticket=nil
	if string.sub(header,1,#marker) == marker then
		local fields=string.sub(header,#marker+1)
		ticket=string.match(fields,'^"generation":"(%d+)",')
		if not ticket then
			local encoding, restored, nextField=string.match(fields,'^"encoding":"(integer:[a-z0-9%-]+)","generation":"(%d+)","([a-z]+)":')
			if (nextField == "origin" or nextField == "value") and preciseIntegerEncoding(encoding) then
				ticket=restored
			end
		end
	end
	if ticket == ARGV[i] then matches[i-1]=1 else matches[i-1]=0 end
end
return matches
`

func (c *Redis) VerifyCacheEpochVersions(parent context.Context, keys []string, versions []uint64) (versionsResult []bool, used bool, resultErr error) {
	defer func() { resultErr = c.cacheLeaseError(parent, resultErr) }()
	op, scoped := c.epochOperation(parent)
	if !scoped {
		return nil, false, nil
	}
	if len(keys) != len(versions) {
		return nil, true, ErrRedisWritePermissionLost
	}
	ctx, cancel := c.contextWithParent(parent)
	defer cancel()
	decoded := make([]bool, len(keys))
	for i := 0; i < len(keys); i += 64 {
		end := min(i+64, len(keys))
		physical := []string{op.view.anchor}
		args := []any{op.view.id}
		for j := i; j < end; j++ {
			physical = append(physical, op.view.dataKey(keys[j]))
			args = append(args, strconv.FormatUint(versions[j], 10))
		}
		reply, err := c.client.Eval(ctx, redisVerifyEpochVersions, physical, args...).Result()
		if err != nil {
			return nil, true, err
		}
		list, ok := reply.([]any)
		if !ok || len(list) != end-i {
			return nil, true, ErrRedisWritePermissionLost
		}
		for k, x := range list {
			value, ok := x.(int64)
			if !ok {
				return nil, true, ErrRedisWritePermissionLost
			}
			decoded[i+k] = value == 1
		}
	}
	return decoded, true, nil
}
