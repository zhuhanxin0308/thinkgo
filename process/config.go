package process

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const (
	maxConcurrency  = 1024                // 每个调度或队列进程允许的最大并发任务数。
	maxInstances    = 128                 // 单个进程定义允许的最大本机副本数。
	maxWaitMS       = 86400000            // 配置的单次等待时间最多一天，单位毫秒。
	Schedule        = "schedule:work"     // 框架调度进程命令。
	Queue           = "queue:work"        // 框架队列进程命令。
	HTTP            = "http"              // HTTP 进程的保留名称。
	ClusterMode     = "cluster"           // 通过 Redis 选举主调度器。
	defaultRedisEnv = "THINKGO_REDIS_URL" // 环境中的 Redis 连接参数名称。
)

// Provider 仅由支持独立托管的命令实现，普通 CLI 命令不加入启动计划。
type Provider interface {
	Process(Config, string) (Spec, error)
}

// Switch 的零值为自动，仅有已启用组件时启动。
type Switch string

func (s *Switch) UnmarshalJSON(value []byte) error {
	switch string(value) {
	case "true", "false":
		*s = Switch(value)
	case `"auto"`:
		*s = ""
	default:
		return errors.New("enabled 只接受布尔值或 auto")
	}
	return nil
}

type Policy struct {
	RestartLimit    int      `json:"restart_limit"`
	RestartWindowMS int64    `json:"restart_window_ms"`
	CooldownMS      int64    `json:"cooldown_ms"`
	MaxDraining     int      `json:"max_draining"`
	DrainWarnMS     int64    `json:"drain_warn_ms"`
	InheritEnv      []string `json:"inherit_env"`
	Enabled         Switch   `json:"enabled"`
	Restart         string   `json:"restart"`
	RestartDelayMS  int64    `json:"restart_delay_ms"`
	MaxDelayMS      int64    `json:"restart_max_delay_ms"`
	StopTimeoutMS   int64    `json:"stop_timeout_ms"`
	ObservationMS   int64    `json:"observation_ms"`
	Instances       int      `json:"instances"`
	DependsOn       []string `json:"depends_on"`
	Health          *Probe   `json:"health"`
	Readiness       *Probe   `json:"readiness"`
}

type Config struct {
	Production bool   `json:"production"`
	RedisEnv   string `json:"redis_url_env"`
	Schedule   struct {
		Enabled     Switch `json:"enabled"`
		Mode        string `json:"mode"`
		Namespace   string `json:"namespace"`
		Concurrency int    `json:"concurrency"`
	} `json:"schedule"`
	Queue struct {
		Enabled     Switch `json:"enabled"`
		Concurrency int    `json:"concurrency"`
	} `json:"queue"`
	Defaults  Policy            `json:"defaults"`
	Processes map[string]Policy `json:"processes"`
}

func ParseConfig(value any) (Config, error) {
	var cfg Config
	data, err := json.Marshal(value)
	if err != nil {
		return cfg, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&cfg); err != nil {
		return cfg, fmt.Errorf("进程配置错误: %w", err)
	}
	if cfg.RedisEnv == "" {
		cfg.RedisEnv = defaultRedisEnv
	}
	mode := cfg.Schedule.Mode
	if mode != "" && mode != "local" && mode != ClusterMode {
		return cfg, errors.New("调度模式只支持 local 或 cluster")
	}
	if mode == ClusterMode && !namePattern.MatchString(cfg.Schedule.Namespace) {
		return cfg, errors.New("集群调度必须指定命名空间")
	}
	if cfg.Queue.Concurrency < 0 || cfg.Queue.Concurrency > maxConcurrency {
		return cfg, errors.New("队列并发度超出范围")
	}
	if cfg.Schedule.Concurrency < 0 || cfg.Schedule.Concurrency > maxConcurrency {
		return cfg, errors.New("调度并发度超出范围")
	}
	if cfg.Defaults.InheritEnv != nil || cfg.Defaults.Instances != 0 || cfg.Defaults.DependsOn != nil || cfg.Defaults.Enabled != "" || cfg.Defaults.Health != nil || cfg.Defaults.Readiness != nil {
		return cfg, errors.New("defaults 只能定义重启与停止策略")
	}
	return cfg, nil
}

func (p Policy) apply(s *Spec) error {
	if p.InheritEnv != nil {
		s.InheritEnv = p.InheritEnv
	}
	if p.RestartLimit != 0 {
		s.RestartLimit = p.RestartLimit
	}
	if p.MaxDraining != 0 {
		s.MaxDraining = p.MaxDraining
	}
	if p.RestartWindowMS != 0 {
		s.RestartWindow = time.Duration(p.RestartWindowMS) * time.Millisecond
	}
	if p.CooldownMS != 0 {
		s.Cooldown = time.Duration(p.CooldownMS) * time.Millisecond
	}
	if p.DrainWarnMS != 0 {
		s.DrainWarn = time.Duration(p.DrainWarnMS) * time.Millisecond
	}
	if p.Health != nil {
		s.Health = *p.Health
	}
	if p.Readiness != nil {
		s.Readiness = *p.Readiness
	}
	for _, ms := range []int64{p.RestartDelayMS, p.MaxDelayMS, p.StopTimeoutMS, p.ObservationMS, p.RestartWindowMS, p.CooldownMS, p.DrainWarnMS} {
		if ms < 0 || ms > maxWaitMS {
			return errors.New("进程等待时间超出范围")
		}
	}
	if p.Restart != "" {
		s.Restart = p.Restart
	}
	if p.RestartDelayMS != 0 {
		s.RestartDelay = time.Duration(p.RestartDelayMS) * time.Millisecond
	}
	if p.MaxDelayMS != 0 {
		s.MaxDelay = time.Duration(p.MaxDelayMS) * time.Millisecond
	}
	if p.StopTimeoutMS != 0 {
		s.StopTimeout = time.Duration(p.StopTimeoutMS) * time.Millisecond
	}
	if p.ObservationMS > 0 {
		s.Observation = time.Duration(p.ObservationMS) * time.Millisecond
	}
	if p.DependsOn != nil {
		s.DependsOn = p.DependsOn
	}
	if p.Enabled == "false" {
		s.Disabled = true
	}
	if p.Instances < 0 || p.Instances > maxInstances {
		return errors.New("进程实例数超出范围")
	}
	return nil
}

// Configure 先按组件是否存在计算启用状态，再覆盖部署策略。依赖多副本服务时等待其全部副本。
func (c Config) Configure(specs []Spec) ([]Spec, error) {
	names := map[string][]string{}
	for _, s := range specs {
		if _, ok := names[s.Name]; ok {
			return nil, fmt.Errorf("进程重名 %q", s.Name)
		}
		names[s.Name] = nil
		if s.Disabled || c.Processes[s.Name].Enabled == "false" {
			continue
		}
		count := c.Processes[s.Name].Instances
		if count > maxInstances || count < 0 || count > 1 && (s.Name == Schedule || s.Name == HTTP) {
			return nil, fmt.Errorf("进程 %s 副本数无效", s.Name)
		}
		if count <= 1 {
			names[s.Name] = []string{s.Name}
			continue
		}
		for i := 1; i <= count; i++ {
			names[s.Name] = append(names[s.Name], fmt.Sprintf("%s:%d", s.Name, i))
		}
	}
	for name := range c.Processes {
		if _, ok := names[name]; !ok {
			return nil, fmt.Errorf("未知进程 %q", name)
		}
	}
	if c.Schedule.Enabled == "true" && len(names[Schedule]) == 0 || c.Queue.Enabled == "true" && len(names[Queue]) == 0 {
		return nil, errors.New("强制启用的内置进程没有可执行组件")
	}
	var out []Spec
	for _, s := range specs {
		s.RestrictEnv = s.RestrictEnv || c.Production
		s.Role = s.Name
		if err := c.Defaults.apply(&s); err != nil {
			return nil, err
		}
		if err := c.Processes[s.Name].apply(&s); err != nil {
			return nil, err
		}
		if s.Disabled {
			continue
		}
		var deps []string
		for _, name := range s.DependsOn {
			if len(names[name]) == 0 {
				return nil, fmt.Errorf("依赖 %q 未启用", name)
			}
			deps = append(deps, names[name]...)
		}
		s.DependsOn = deps
		for _, name := range names[s.Name] {
			instance := s
			instance.Name = name
			out = append(out, instance)
		}
	}
	return out, nil
}
