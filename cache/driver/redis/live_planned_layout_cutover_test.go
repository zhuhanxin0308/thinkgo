//go:build integration

package redis

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// This deliberately leaves the previous layouts intact, as a real cutover
// does. Run only on a disposable isolated Redis instance, never a shared DB.
func TestLivePlannedRedisLayoutColdCutover(t *testing.T) {
	if os.Getenv("THINKGO_LIVE_REDIS_DISPOSABLE") != "1" {
		t.Skip("requires an explicitly disposable Redis: THINKGO_LIVE_REDIS_DISPOSABLE=1")
	}
	config, ok, err := liveRedisConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("set THINKGO_LIVE_REDIS_HOST and THINKGO_LIVE_REDIS_PORT")
	}
	testPlannedRedisLayoutColdCutover(t, config, fmt.Sprintf("thinkgo:cutover:%d:%d:", os.Getpid(), time.Now().UnixNano()))
}
