package httpconfig

import (
	"fmt"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/middleware"
	"github.com/zhuhanxin0308/thinkgo/v3/ratelimit"
)

const (
	defaultRateLimitRate          = 100
	defaultRateLimitPeriodSeconds = 60
	defaultRateLimitBurst         = 100
	defaultRateLimitMaxKeys       = 100_000
	maximumRateLimitPeriodSeconds = 365 * 24 * 60 * 60
	maximumRateLimitKeys          = 10_000_000
)

// RateLimit 校验限流配置并返回中间件与启用状态。
func RateLimit(values map[string]interface{}) (*middleware.RateLimit, bool, error) {
	allowed := map[string]struct{}{
		"enable": {}, "rate": {}, "period_seconds": {}, "burst": {}, "max_keys": {},
	}
	for key := range values {
		if _, exists := allowed[key]; !exists {
			return nil, false, fmt.Errorf("rate_limit 配置包含未知字段 %q", key)
		}
	}
	enabled, err := securityHeaderBool(values, "enable", false)
	if err != nil || !enabled {
		return nil, enabled, err
	}
	rate, err := integer("rate_limit", values, "rate", defaultRateLimitRate)
	if err != nil {
		return nil, true, err
	}
	periodSeconds, err := integer("rate_limit", values, "period_seconds", defaultRateLimitPeriodSeconds)
	if err != nil || periodSeconds <= 0 || periodSeconds > maximumRateLimitPeriodSeconds {
		if err == nil {
			err = fmt.Errorf("rate_limit.period_seconds 必须在 1 到 %d 之间", maximumRateLimitPeriodSeconds)
		}
		return nil, true, err
	}
	burst, err := integer("rate_limit", values, "burst", defaultRateLimitBurst)
	if err != nil {
		return nil, true, err
	}
	maxKeys, err := integer("rate_limit", values, "max_keys", defaultRateLimitMaxKeys)
	if err != nil || maxKeys <= 0 || maxKeys > maximumRateLimitKeys {
		if err == nil {
			err = fmt.Errorf("rate_limit.max_keys 必须在 1 到 %d 之间", maximumRateLimitKeys)
		}
		return nil, true, err
	}
	limit := ratelimit.Limit{Rate: rate, Period: time.Duration(periodSeconds) * time.Second, Burst: burst}
	if _, err = ratelimit.Validate(limit); err != nil {
		return nil, true, fmt.Errorf("rate_limit 策略非法: %w", err)
	}
	store, err := ratelimit.NewMemoryStore(maxKeys)
	if err != nil {
		return nil, true, err
	}
	handler, err := middleware.NewRateLimit(middleware.RateLimitConfig{Store: store, Limit: limit})
	return handler, true, err
}
