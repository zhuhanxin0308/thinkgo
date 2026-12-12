package redis

import (
	"context"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

const (
	maxEpochMaintenanceScopes = 128
	epochMaintenancePage      = 64
	epochMaintenanceInterval  = time.Second
)

type epochMaintenanceState struct {
	id                      string
	running                 bool
	last                    time.Time
	oldCursor, fieldsCursor uint64
	phase                   uint8
	safe                    uint64
}

const redisSweepOldEpoch = `
if redis.call("HGET",KEYS[1],"epoch") ~= ARGV[1] then return 0 end
local prefix=KEYS[1]..":"
local keys={}
for i=2,#KEYS do
	local key=KEYS[i]
	if string.sub(key,1,string.len(prefix)) == prefix then
		local rest=string.sub(key,string.len(prefix)+1)
		local kind,epoch=string.match(rest,"^([a-z]+):([0-9a-f]+):")
		if (kind=="data" or kind=="lock" or kind=="ticket") and string.len(epoch)==32 and epoch~=ARGV[1] then
			table.insert(keys,key)
		end
	end
end
if #keys>0 then redis.call("DEL",unpack(keys)) end
return 1
`

func oldEpochCandidate(anchor, key, id string) bool {
	rest, same := strings.CutPrefix(key, anchor+":")
	if !same {
		return false
	}
	kind, rest, ok := strings.Cut(rest, ":")
	if !ok || (kind != "data" && kind != "lock" && kind != "ticket") {
		return false
	}
	epoch, _, ok := strings.Cut(rest, ":")
	if !ok || epoch == id || len(epoch) != 32 {
		return false
	}
	_, err := hex.DecodeString(epoch)
	return err == nil
}

func (c *Redis) epochCleanupStep(ctx context.Context, view redisEpochView, state *epochMaintenanceState) error {
	names, next, err := c.client.Scan(ctx, state.oldCursor, redisScanPattern(view.anchor+":"), epochMaintenancePage).Result()
	if err != nil {
		return err
	}
	for start := 0; start < len(names); start += epochMaintenancePage {
		sample := names[start:min(start+epochMaintenancePage, len(names))]
		keys := []string{view.anchor}
		for _, key := range sample {
			if oldEpochCandidate(view.anchor, key, view.id) {
				keys = append(keys, key)
			}
		}
		if len(keys) > 1 {
			if err := redisEpochPermissionResult(c.client.Eval(ctx, redisSweepOldEpoch, keys, view.id)); err != nil {
				return err
			}
		}
	}
	state.oldCursor = next
	return nil
}

func (c *Redis) epochExactCleanupStep(ctx context.Context, view redisEpochView, state *epochMaintenanceState) error {
	switch state.phase {
	case 0:
		raw, err := c.client.Eval(ctx, redisEpochReadBarrier, []string{view.anchor}, view.id).Text()
		if err != nil {
			return err
		}
		safe, err := strconv.ParseUint(raw, 10, 64)
		if err != nil {
			return err
		}
		state.safe, state.fieldsCursor, state.phase = safe, 0, 1
	case 1:
		fields, next, err := c.client.HScan(ctx, view.anchor, state.fieldsCursor, "permit:*", epochMaintenancePage).Result()
		if err != nil {
			return err
		}
		if len(fields)%2 != 0 {
			return ErrRedisWritePermissionLost
		}
		for i := 0; i < len(fields); i += 2 {
			ticket, ok := strings.CutPrefix(fields[i], "permit:")
			if !ok || !strings.HasPrefix(ticket, view.anchor+":ticket:"+view.id+":") {
				return ErrRedisWritePermissionLost
			}
			origin, err := strconv.ParseUint(fields[i+1], 10, 64)
			if err != nil || origin == 0 {
				return ErrRedisWritePermissionLost
			}
			r, err := c.client.Eval(ctx, redisEpochCheckPermitForCompaction, []string{view.anchor, ticket}, view.id).Int64()
			if err != nil {
				return err
			}
			if r < 0 {
				return ErrRedisWritePermissionLost
			}
			if r > 0 {
				state.safe = min(state.safe, origin-1)
			}
		}
		state.fieldsCursor = next
		if next == 0 {
			state.phase = 2
			if state.safe == 0 {
				state.phase = 0
			}
		}
	case 2:
		fields, next, err := c.client.HScan(ctx, view.anchor, state.fieldsCursor, "exact:*", epochMaintenancePage).Result()
		if err != nil {
			return err
		}
		if len(fields)%2 != 0 {
			return ErrRedisWritePermissionLost
		}
		keys := []string{view.anchor}
		args := []any{view.id, strconv.FormatUint(state.safe, 10), epochExactFixedCharge}
		flush := func() error {
			if len(keys) == 1 {
				return nil
			}
			err := redisEpochPermissionResult(c.client.Eval(ctx, redisEpochRetireExact, keys, args...))
			keys, args = keys[:1], args[:3]
			return err
		}
		for i := 0; i < len(fields); i += 2 {
			logical, ok := strings.CutPrefix(fields[i], "exact:")
			value, err := strconv.ParseUint(fields[i+1], 10, 64)
			if !ok || err != nil || value == 0 {
				return ErrRedisWritePermissionLost
			}
			if value > state.safe {
				continue
			}
			keys = append(keys, view.dataKey(logical))
			args = append(args, logical)
			if len(keys) > epochMaintenancePage {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		if err := flush(); err != nil {
			return err
		}
		state.fieldsCursor = next
		if next == 0 {
			state.phase = 0
		}
	}
	return nil
}

// Opportunistic housekeeping never determines an operation's success. Work
// is scoped, rate-limited, paged and cancellable. Every retiring write checks
// the current anchor again; an old maintenance worker cannot delete a new epoch.
func (c *Redis) tickEpochMaintenance(parent context.Context, view redisEpochView) {
	if !c.epochJanitor {
		return
	}
	now := time.Now()
	c.epochGCMu.Lock()
	state := c.epochGC[view.anchor]
	if state == nil {
		if c.epochGC == nil {
			c.epochGC = make(map[string]*epochMaintenanceState)
		}
		if len(c.epochGC) >= maxEpochMaintenanceScopes {
			var oldest string
			var timeOldest time.Time
			for key, value := range c.epochGC {
				if !value.running && (oldest == "" || value.last.Before(timeOldest)) {
					oldest, timeOldest = key, value.last
				}
			}
			if oldest == "" {
				c.epochGCMu.Unlock()
				return
			}
			delete(c.epochGC, oldest)
		}
		state = &epochMaintenanceState{id: view.id}
		c.epochGC[view.anchor] = state
	}
	if state.running || now.Sub(state.last) < epochMaintenanceInterval {
		c.epochGCMu.Unlock()
		return
	}
	if state.id != view.id {
		*state = epochMaintenanceState{id: view.id}
	}
	state.running, state.last = true, now
	c.epochGCMu.Unlock()
	defer func() { c.epochGCMu.Lock(); state.running = false; c.epochGCMu.Unlock() }()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), min(c.opTimeout, 50*time.Millisecond))
	defer cancel()
	_ = c.epochCleanupStep(ctx, view, state)
	_ = c.epochExactCleanupStep(ctx, view, state)
}
