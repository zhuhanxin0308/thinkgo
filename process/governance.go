package process

import (
	"errors"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	defaultLimit     = 5               // 同一窗口内触发冷却的异常退出次数。
	defaultCooldown  = 5 * time.Minute // 冷却结束后只试启一次。
	defaultDrainWarn = 5 * time.Minute // 排空超过五分钟记录告警，继续等待。
	defaultDraining  = 1               // 同一角色允许同时排空的代数。
)

func (s *Spec) governance() error {
	if s.Role == "" {
		s.Role = s.Name
	}
	if s.RestartLimit == 0 {
		s.RestartLimit = defaultLimit
	}
	if s.RestartWindow == 0 {
		s.RestartWindow = stableWindow
	}
	if s.Cooldown == 0 {
		s.Cooldown = defaultCooldown
	}
	if s.MaxDraining == 0 {
		s.MaxDraining = defaultDraining
	}
	if s.DrainWarn == 0 {
		s.DrainWarn = defaultDrainWarn
	}
	if s.RestartLimit < 1 || s.RestartWindow < 0 || s.Cooldown < 0 || s.MaxDraining < 1 || s.DrainWarn < 0 {
		return errors.New("重启或排空策略无效")
	}
	s.InheritEnv = slices.Clone(s.InheritEnv)
	for _, k := range s.InheritEnv {
		if k == "" || strings.ContainsAny(k, "=\x00") || reservedEnv(k) {
			return errors.New("进程环境变量白名单包含非法或保留名称")
		}
	}
	return nil
}

// Environment 对受管进程及只读清单进程使用相同的继承规则。
func (s Spec) Environment() []string {
	return slices.DeleteFunc(os.Environ(), func(pair string) bool {
		k, _, _ := strings.Cut(pair, "=")
		if reservedEnv(k) {
			return true
		}
		if !s.RestrictEnv {
			return false
		}
		switch strings.ToUpper(k) {
		case "SYSTEMROOT", "WINDIR", "PATH", "PATHEXT", "TEMP", "TMP", "TMPDIR", "HOME", "LOCALAPPDATA", "USERPROFILE", "XDG_CACHE_HOME", "LANG", "TZ":
			return false
		}
		return !slices.Contains(s.InheritEnv, k)
	})
}

type restartBudget struct {
	failures []time.Time
	trial    bool
}

func (b *restartBudget) exhausted(s Spec, started, now time.Time) bool {
	if now.Sub(started) >= s.RestartWindow {
		*b = restartBudget{}
	}
	threshold := now.Add(-s.RestartWindow)
	for len(b.failures) > 0 && b.failures[0].Before(threshold) {
		b.failures = b.failures[1:]
	}
	b.failures = append(b.failures, now)
	if b.trial || len(b.failures) >= s.RestartLimit {
		b.failures = nil
		b.trial = true
		return true
	}
	return false
}

// 同一次交接中的所有副本共享代号。只统计仍未排空的旧代。
func (m *Manager) capacity(r *role) error {
	seen := map[uint64]bool{}
	for _, old := range m.retiring {
		if old.spec.Role == r.spec.Role {
			seen[old.generation] = true
		}
	}
	if len(seen) >= r.spec.MaxDraining {
		return errors.New("该角色的旧版本仍在排空，已达到并存上限")
	}
	return nil
}
