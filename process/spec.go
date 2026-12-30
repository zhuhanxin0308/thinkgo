// Package process 管理独立操作系统进程，不依赖具体的业务应用或任务存储。
package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3/env"
)

const (
	Always             = "always"         // 除主动关闭外一律重新启动。
	OnFailure          = "on-failure"     // 仅在进程异常退出时重启。
	Never              = "never"          // 退出后等待人工启动。
	defaultDelay       = time.Second      // 首次重启的基础等待时间。
	defaultMaximum     = time.Minute      // 默认重启等待上限。
	defaultStop        = 30 * time.Second // 请求退出后默认等待的时间。
	checkTimeout       = 2 * time.Second  // 单次健康探测超时。
	defaultInterval    = 5 * time.Second  // 两次探测之间的间隔。
	defaultFailures    = 3                // 连续探测失败后重启的阈值。
	stableWindow       = time.Minute      // 持续稳定运行满一分钟后重置退避。
	defaultObservation = 30 * time.Second // 升级候选接手后默认持续观察三十秒。
)

type Probe struct {
	Type        string        `json:"type"`
	Target      string        `json:"target"`
	DialAddress string        `json:"-"` // 内置 HTTP 探针的实际监听地址，证书和 Host 仍按目标 URL 校验。
	Interval    time.Duration `json:"-"`
	IntervalMS  int64         `json:"interval_ms"`
	Failures    int           `json:"failures"`
}

// Spec 由发现阶段构造，Command 始终是参数数组，不经 Shell 解析。
type Spec struct {
	Role                                string // 扩容前的逻辑角色，跨副本共同计算排空上限。
	RestartLimit, MaxDraining           int
	RestartWindow, Cooldown, DrainWarn  time.Duration
	RestrictEnv                         bool
	InheritEnv                          []string
	Digest                              string // 生产制品启动前与已验签的完整摘要核对。
	Name                                string
	Command                             []string
	Directory, EnvFile                  string
	Env                                 map[string]string
	DependsOn                           []string
	Restart                             string
	RestartDelay, MaxDelay, StopTimeout time.Duration
	Observation                         time.Duration // 代码升级观察期，配置重读不延迟。
	Health                              Probe
	Readiness                           Probe
	Revision                            string // 副本使用的非敏感配置标记，用于识别需要重启的进程。
	Disabled                            bool
	Managed                             bool   // 框架子命令以标准输入关闭作为取消信号。
	Handoff                             bool   // 通过 Serve 完成待命、接管、暂停与排空。
	Drain                               bool   // 能响应独立排空通知，流量切换由外部网关负责。
	BuildID                             string // 构建标识，不含命令参数和配置。
}

// External 允许项目声明任意语言实现的常驻服务。
type External struct{ Spec }

func (e *External) ProcessSpec() *Spec { return &e.Spec }

type Definition interface {
	Configure()
	ProcessSpec() *Spec
}

var namePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:-]{0,127}$`)

func (p *Probe) validate() error {
	if p.IntervalMS < 0 || p.IntervalMS > maxWaitMS {
		return errors.New("健康检查间隔超出范围")
	}
	if p.IntervalMS != 0 {
		p.Interval = time.Duration(p.IntervalMS) * time.Millisecond
	}
	if p.Interval == 0 {
		p.Interval = defaultInterval
	}
	if p.Failures == 0 {
		p.Failures = defaultFailures
	}
	if p.Interval < 0 || p.Failures < 1 || time.Duration(p.Failures) > time.Duration(1<<63-1)/p.Interval {
		return errors.New("健康检查间隔或次数无效")
	}
	switch p.Type {
	case "", "process":
		if p.Target == "" {
			return nil
		}
	case "tcp":
		host, port, err := net.SplitHostPort(p.Target)
		if err == nil && host != "" && port != "" {
			return nil
		}
	case "http":
		u, err := url.Parse(p.Target)
		if err == nil && u.User == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https") {
			return nil
		}
	case "heartbeat":
		if p.Target == "" {
			return nil
		}
	}
	return errors.New("健康检查类型或目标无效")
}

func (p Probe) check(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, checkTimeout)
	defer cancel()
	switch p.Type {
	case "", "process":
		return nil
	case "tcp":
		conn, err := new(net.Dialer).DialContext(ctx, "tcp", p.Target)
		if err != nil {
			return err
		}
		return conn.Close()
	case "http":
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.Target, nil)
		if err != nil {
			return err
		}
		client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		if p.DialAddress != "" {
			// 直连当前监听器，不经环境代理或公共域名解析，避免把网关的响应当成本机就绪。
			client.Transport = &http.Transport{
				DisableKeepAlives: true,
				DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					dialer := net.Dialer{Timeout: checkTimeout}
					return dialer.DialContext(ctx, network, p.DialAddress)
				},
			}
		}
		r, err := client.Do(req)
		if err != nil {
			return err
		}
		defer r.Body.Close()
		if r.StatusCode >= http.StatusOK && r.StatusCode < http.StatusMultipleChoices {
			return nil
		}
	case "heartbeat":
		st, err := os.Stat(p.Target)
		if err == nil && time.Since(st.ModTime()) <= p.Interval*time.Duration(p.Failures) {
			return nil
		}
	}
	return errors.New("进程未通过检查")
}

func (s *Spec) resolve(base string) error {
	if err := s.governance(); err != nil {
		return err
	}
	if (s.Handoff || s.Drain) && !s.Managed {
		return errors.New("交接协议需要托管的子进程")
	}
	if !namePattern.MatchString(s.Name) || len(s.Command) == 0 || strings.TrimSpace(s.Command[0]) == "" {
		return errors.New("进程名称或命令为空或非法")
	}
	if s.Restart == "" {
		s.Restart = Always
	}
	if s.Restart != Always && s.Restart != Never && s.Restart != OnFailure {
		return errors.New("重启策略无效")
	}
	if s.RestartDelay == 0 {
		s.RestartDelay = defaultDelay
	}
	if s.MaxDelay == 0 {
		s.MaxDelay = defaultMaximum
	}
	if s.StopTimeout == 0 {
		s.StopTimeout = defaultStop
	}
	if s.Observation == 0 {
		s.Observation = defaultObservation
	}
	if s.Observation < 0 {
		return errors.New("升级观察期无效")
	}
	if s.StopTimeout < 0 || s.RestartDelay < 0 || s.MaxDelay < s.RestartDelay {
		return errors.New("进程等待时间无效")
	}
	if err := s.Health.validate(); err != nil {
		return err
	}
	if err := s.Readiness.validate(); err != nil {
		return err
	}
	if !filepath.IsAbs(s.Directory) {
		s.Directory = filepath.Join(base, s.Directory)
	}
	dir, err := os.Stat(s.Directory)
	if err != nil || !dir.IsDir() {
		return errors.New("工作目录不可用")
	}
	s.Command = slices.Clone(s.Command)
	s.DependsOn = slices.Clone(s.DependsOn)
	target := s.Command[0]
	if !filepath.IsAbs(target) && strings.ContainsAny(target, "/\\") {
		target = filepath.Join(s.Directory, target)
	}
	exe, err := exec.LookPath(target)
	if err != nil {
		return err
	}
	s.Command[0] = exe
	values := make(map[string]string)
	if s.EnvFile != "" {
		path := s.EnvFile
		if !filepath.IsAbs(path) {
			path = filepath.Join(s.Directory, path)
		}
		vars := env.NewEnv()
		if _, err := os.Stat(path); err != nil {
			return err
		}
		if err := vars.Load(path); err != nil {
			return fmt.Errorf("加载进程环境文件失败: %w", err)
		}
		values = vars.FileValues()
	}
	maps.Copy(values, s.Env)
	s.Env = values
	return nil
}

// Plan 先校验全部进程再返回依赖优先的稳定顺序。关闭时按相反顺序执行。
func Plan(base string, list []Spec) ([]Spec, error) {
	base, err := filepath.Abs(base)
	if err != nil {
		return nil, err
	}
	byName := map[string]Spec{}
	for _, s := range list {
		if s.Disabled {
			continue
		}
		if _, ok := byName[s.Name]; ok {
			return nil, fmt.Errorf("进程重名 %q", s.Name)
		}
		if err := s.resolve(base); err != nil {
			return nil, fmt.Errorf("进程 %q: %w", s.Name, err)
		}
		byName[s.Name] = s
	}
	var sorted []Spec
	visited, visiting := map[string]bool{}, map[string]bool{}
	var visit func(string) error
	visit = func(name string) error {
		if visited[name] {
			return nil
		}
		if visiting[name] {
			return fmt.Errorf("进程存在循环依赖 %q", name)
		}
		s, ok := byName[name]
		if !ok {
			return fmt.Errorf("依赖的进程不存在或未启用 %q", name)
		}
		visiting[name] = true
		for _, dep := range s.DependsOn {
			if err := visit(dep); err != nil {
				return err
			}
		}
		visited[name] = true
		sorted = append(sorted, s)
		return nil
	}
	for _, s := range list {
		if !s.Disabled {
			if err := visit(s.Name); err != nil {
				return nil, err
			}
		}
	}
	return sorted, nil
}

// Run 用于在外部部署平台上独立运行单个进程。
func Run(ctx context.Context, base string, spec Spec, out io.Writer) error {
	spec.Restart = Never
	spec.DependsOn = nil
	plan, err := Plan(base, []Spec{spec})
	if err != nil {
		return err
	}
	if len(plan) == 0 {
		return errors.New("进程已禁用")
	}
	p, err := start(plan[0], out)
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		p.stop()
		return nil
	case <-p.done:
		return p.result
	}
}
