package schedule

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	leaderTTL     = 10 * time.Second       // 主调度及防重叠租约有效期。
	renewEvery    = leaderTTL / 3          // 长任务租约续期间隔。
	redisTimeout  = 700 * time.Millisecond // 单次协调操作的最长等待时间。
	slotRetention = 48 * time.Hour         // 每条计划只保留最近一次调度时刻。
	tokenBytes    = 16                     // 每个租约持有者的随机标识字节数。
)

type Cluster struct {
	client                   redis.UniversalClient
	prefix, owner, namespace string
}

func token() string {
	var raw [tokenBytes]byte
	rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

// NewCluster 同一应用的所有副本必须使用相同的命名空间，客户端由调用方关闭。
func NewCluster(client redis.UniversalClient, namespace string) (*Cluster, error) {
	if client == nil || !validName.MatchString(namespace) {
		return nil, errors.New("调度集群需要 Redis 和独立命名空间")
	}
	return &Cluster{client: client, prefix: "thinkgo:schedule:{" + namespace + "}:", owner: token(), namespace: namespace}, nil
}

var elect = redis.NewScript(`
local current=redis.call('GET',KEYS[1])
if current and current~=ARGV[1] then return 0 end
redis.call('SET',KEYS[1],ARGV[1],'PX',ARGV[2])
return 1`)

// 领取时再次校验主身份。即使实例暂停后恢复，也不能覆盖新主或重新执行相同时间槽。
var claimSlot = redis.NewScript(`
if redis.call('GET',KEYS[1])~=ARGV[1] then return 0 end
local last=redis.call('GET',KEYS[2])
if last and tonumber(last)>=tonumber(ARGV[2]) then return 0 end
redis.call('SET',KEYS[2],ARGV[2],'PX',ARGV[3])
if ARGV[4]~='' and not redis.call('SET',KEYS[3],ARGV[4],'PX',ARGV[5],'NX') then return 0 end
return 1`)

var renew = redis.NewScript(`
if redis.call('GET',KEYS[1])~=ARGV[1] then return 0 end
if ARGV[2]=='0' then redis.call('DEL',KEYS[1])
else redis.call('PEXPIRE',KEYS[1],ARGV[2]) end
return 1`)

func (c *Cluster) eval(ctx context.Context, script *redis.Script, keys []string, args ...any) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, redisTimeout)
	defer cancel()
	result, err := script.Run(ctx, c.client, keys, args...).Int()
	return result == 1, err
}
func (c *Cluster) lead(ctx context.Context) (bool, error) {
	return c.eval(ctx, elect, []string{c.prefix + "leader"}, c.owner, leaderTTL.Milliseconds())
}
func (c *Cluster) claim(ctx context.Context, name string, slot time.Time, id string) (bool, error) {
	return c.eval(ctx, claimSlot, []string{c.prefix + "leader", c.prefix + "last:" + name, c.prefix + "run:" + name}, c.owner, slot.UnixMilli(), slotRetention.Milliseconds(), id, leaderTTL.Milliseconds())
}
func (c *Cluster) touch(ctx context.Context, name, id string, keep bool) (bool, error) {
	var ttl int64
	if keep {
		ttl = leaderTTL.Milliseconds()
	}
	return c.eval(ctx, renew, []string{c.prefix + "run:" + name}, id, ttl)
}
func (c *Cluster) acquire(ctx context.Context, cancel context.CancelFunc, t Task, slot time.Time) (func(), error) {
	var id string
	if t.exclusive {
		id = token()
	}
	ok, err := c.claim(ctx, t.Name, slot, id)
	if !ok || err != nil {
		return nil, err
	}
	if id == "" {
		return func() {}, nil
	}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(renewEvery)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				if ok, err := c.touch(ctx, t.Name, id, true); !ok || err != nil {
					cancel()
					return
				}
			}
		}
	}()
	return func() {
		close(stop)
		<-done
		_, _ = c.touch(context.WithoutCancel(ctx), t.Name, id, false)
	}, nil
}
