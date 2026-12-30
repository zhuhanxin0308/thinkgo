package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/zhuhanxin0308/thinkgo/v3"
	"github.com/zhuhanxin0308/thinkgo/v3/context"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/httplistener"
)

var ErrInvalidHTTPConfig = errors.New("HTTP 配置非法")

const defaultRequestEndTimeout = 2 * time.Second

const defaultMaxOutstandingRequests = 2048
const defaultMaxOutstandingBodyBytes int64 = 256 << 20

type serverConf struct {
	Host                    string
	Domain                  string
	Port                    int
	EnableTLS               bool
	CertFile                string
	KeyFile                 string
	EnableHTTP3             bool
	MethodOverrideDisabled  bool
	AllowedHosts            []string
	TrustedProxies          []string
	TrustedProxySet         *context.TrustedProxySet
	ReadHeaderTimeout       time.Duration
	ReadTimeout             time.Duration
	WriteTimeout            time.Duration
	IdleTimeout             time.Duration
	ShutdownTimeout         time.Duration
	RequestEndTimeout       time.Duration
	MaxOutstandingRequests  int
	MaxHeaderBytes          int
	MaxBodyBytes            int64
	MaxOutstandingBodyBytes int64
	MultipartMemory         int64
}

type compressionConf struct {
	Enable  bool
	MinSize int
	Levels  map[string]int
}

func parseHTTPConfig(app *framework.App) (serverConf, compressionConf, error) {
	return parseHTTPConfigSource(app, false)
}

// parseHostHTTPConfig 与部署诊断共用宿主来源选择。原生应用（包括没有
// catalog 的子实例）使用项目快照，普通应用使用当前配置服务。
func parseHostHTTPConfig(app *framework.App) (serverConf, compressionConf, error) {
	return parseHTTPConfigSource(app, true)
}

func parseHTTPConfigSource(app *framework.App, host bool) (serverConf, compressionConf, error) {
	var raw interface{}
	var err error
	if host {
		raw, err = httplistener.HostApplicationConfig(app)
	} else {
		raw, err = httplistener.ApplicationConfig(app, false)
	}
	if err != nil {
		return serverConf{}, compressionConf{}, invalidHTTPConfig("%v", err)
	}
	return parseHTTPApplicationConfigAtPath(raw, app.BasePath)
}

func parseHTTPApplicationConfigAtPath(raw interface{}, basePath string) (serverConf, compressionConf, error) {
	server, compression, err := parseHTTPApplicationConfig(raw)
	if err != nil {
		return serverConf{}, compressionConf{}, err
	}
	// Deployment checks and every TCP/HTTP3 listener must load the same material,
	// even when the launcher uses a different working directory.
	material := (httplistener.TLSConfig{Enable: server.EnableTLS, CertFile: server.CertFile, KeyFile: server.KeyFile}).AtPath(basePath)
	server.CertFile = material.CertFile
	server.KeyFile = material.KeyFile
	return server, compression, nil
}

func parseHTTPApplicationConfig(raw interface{}) (serverConf, compressionConf, error) {
	applicationValues, err := strictConfigMap(raw, "app")
	if err != nil {
		return serverConf{}, compressionConf{}, err
	}
	serverValues, err := strictConfigMap(applicationValues["server"], "app.server")
	if err != nil {
		return serverConf{}, compressionConf{}, err
	}
	if err = rejectUnknownConfigKeys(serverValues, "app.server", map[string]bool{
		"domain": true, "host": true, "port": true, "allowed_hosts": true, "trusted_proxies": true,
		"tls": true, "http3": true, "read_header_timeout_ms": true, "read_timeout_ms": true,
		"write_timeout_ms": true, "idle_timeout_ms": true, "shutdown_timeout_ms": true,
		"request_end_timeout_ms":     true,
		"max_outstanding_requests":   true,
		"max_outstanding_body_bytes": true,
		"max_header_bytes":           true, "max_body_bytes": true, "multipart_max_memory_mb": true, "method_override": true,
	}); err != nil {
		return serverConf{}, compressionConf{}, err
	}
	server, err := parseServerConfig(serverValues)
	if err != nil {
		return serverConf{}, compressionConf{}, err
	}
	compressionValues, err := strictConfigMap(applicationValues["compression"], "app.compression")
	if err != nil {
		return serverConf{}, compressionConf{}, err
	}
	if err = rejectUnknownConfigKeys(compressionValues, "app.compression", map[string]bool{
		"enable": true, "min_size": true, "levels": true, "level": true,
	}); err != nil {
		return serverConf{}, compressionConf{}, err
	}
	compression, err := parseCompressionConfig(compressionValues)
	if err != nil {
		return serverConf{}, compressionConf{}, err
	}
	return server, compression, nil
}

func parseServerConfig(values map[string]interface{}) (serverConf, error) {
	config := serverConf{
		Host:                    framework.DefaultServerHost,
		Port:                    8000,
		AllowedHosts:            []string{},
		TrustedProxies:          []string{},
		ReadHeaderTimeout:       2 * time.Second,
		ReadTimeout:             10 * time.Second,
		WriteTimeout:            15 * time.Second,
		IdleTimeout:             60 * time.Second,
		ShutdownTimeout:         5 * time.Second,
		RequestEndTimeout:       defaultRequestEndTimeout,
		MaxOutstandingRequests:  defaultMaxOutstandingRequests,
		MaxHeaderBytes:          1 << 20,
		MaxBodyBytes:            context.DefaultMaxBodyBytes,
		MaxOutstandingBodyBytes: defaultMaxOutstandingBodyBytes,
		MultipartMemory:         32 << 20,
	}

	var err error
	if config.Host, err = configString(values, "host", config.Host); err != nil {
		return serverConf{}, err
	}
	config.Domain, _ = values["domain"].(string)
	normalizedHost, validHost := normalizeBindHost(config.Host)
	if !validHost {
		return serverConf{}, invalidHTTPConfig("app.server.host %q 非法", config.Host)
	}
	config.Host = normalizedHost
	port, err := configInteger(values, "port", int64(config.Port), 1, 65535)
	if err != nil {
		return serverConf{}, err
	}
	config.Port = int(port)

	config.AllowedHosts, err = configStringList(values, "allowed_hosts", config.AllowedHosts)
	if err != nil {
		return serverConf{}, err
	}
	config.TrustedProxies, err = configStringList(values, "trusted_proxies", config.TrustedProxies)
	if err != nil {
		return serverConf{}, err
	}

	tls, err := httplistener.ParseTLS(values["tls"])
	if err != nil {
		return serverConf{}, invalidHTTPConfig("%v", err)
	}
	config.EnableTLS = tls.Enable
	config.CertFile = tls.CertFile
	config.KeyFile = tls.KeyFile
	if config.EnableHTTP3, err = configBool(values, "http3", false); err != nil {
		return serverConf{}, err
	}
	if config.EnableHTTP3 && !config.EnableTLS {
		return serverConf{}, invalidHTTPConfig("启用 HTTP/3 时必须同时启用 TLS")
	}
	methodOverride, err := configBool(values, "method_override", true)
	if err != nil {
		return serverConf{}, err
	}
	config.MethodOverrideDisabled = !methodOverride

	if config.ReadHeaderTimeout, err = configDuration(values, "read_header_timeout_ms", config.ReadHeaderTimeout); err != nil {
		return serverConf{}, err
	}
	if config.ReadTimeout, err = configDuration(values, "read_timeout_ms", config.ReadTimeout); err != nil {
		return serverConf{}, err
	}
	if config.WriteTimeout, err = configDuration(values, "write_timeout_ms", config.WriteTimeout); err != nil {
		return serverConf{}, err
	}
	if config.IdleTimeout, err = configDuration(values, "idle_timeout_ms", config.IdleTimeout); err != nil {
		return serverConf{}, err
	}
	if config.ShutdownTimeout, err = configDuration(values, "shutdown_timeout_ms", config.ShutdownTimeout); err != nil {
		return serverConf{}, err
	}
	if config.RequestEndTimeout, err = configDuration(values, "request_end_timeout_ms", config.RequestEndTimeout); err != nil {
		return serverConf{}, err
	}
	maximumRequests, err := configInteger(values, "max_outstanding_requests", int64(config.MaxOutstandingRequests), 1, 1<<20)
	if err != nil {
		return serverConf{}, err
	}
	config.MaxOutstandingRequests = int(maximumRequests)
	if config.ReadTimeout < config.ReadHeaderTimeout {
		return serverConf{}, invalidHTTPConfig("read_timeout_ms 不能小于 read_header_timeout_ms")
	}
	maxHeader, err := configInteger(values, "max_header_bytes", int64(config.MaxHeaderBytes), 1024, 64<<20)
	if err != nil {
		return serverConf{}, err
	}
	config.MaxHeaderBytes = int(maxHeader)
	if config.MaxBodyBytes, err = configInteger(values, "max_body_bytes", config.MaxBodyBytes, 1, 1<<30); err != nil {
		return serverConf{}, err
	}
	if config.MaxOutstandingBodyBytes, err = configInteger(values, "max_outstanding_body_bytes", config.MaxOutstandingBodyBytes, 1, math.MaxInt64); err != nil {
		return serverConf{}, err
	}
	multipartMB, err := configInteger(values, "multipart_max_memory_mb", config.MultipartMemory>>20, 1, 1024)
	if err != nil {
		return serverConf{}, err
	}
	config.MultipartMemory = multipartMB << 20

	config.AllowedHosts, err = normalizeAllowedHosts(config.AllowedHosts)
	if err != nil {
		return serverConf{}, err
	}
	config.TrustedProxySet, err = context.CompileTrustedProxies(config.TrustedProxies)
	if err != nil {
		return serverConf{}, invalidHTTPConfig("受信代理配置错误: %v", err)
	}
	return config, nil
}

func parseCompressionConfig(values map[string]interface{}) (compressionConf, error) {
	config := compressionConf{MinSize: 1024, Levels: make(map[string]int)}
	var err error
	if config.Enable, err = configBool(values, "enable", false); err != nil {
		return compressionConf{}, err
	}
	minSize, err := configInteger(values, "min_size", int64(config.MinSize), 0, 8<<20)
	if err != nil {
		return compressionConf{}, err
	}
	config.MinSize = int(minSize)

	_, hasLevels := values["levels"]
	_, hasLegacyLevel := values["level"]
	if hasLevels && hasLegacyLevel {
		return compressionConf{}, invalidHTTPConfig("app.compression.level 与 levels 不能同时配置")
	}
	if hasLevels {
		levels, err := compressionLevelMap(values["levels"])
		if err != nil {
			return compressionConf{}, err
		}
		for algorithm, rawLevel := range levels {
			algorithm = strings.ToLower(strings.TrimSpace(algorithm))
			if _, duplicated := config.Levels[algorithm]; duplicated {
				return compressionConf{}, invalidHTTPConfig("压缩算法 %s 重复配置", algorithm)
			}
			level, err := exactConfigInteger(rawLevel)
			if err != nil || !validCompressionLevel(algorithm, level) {
				return compressionConf{}, invalidHTTPConfig("压缩算法 %s 的等级 %v 非法", algorithm, rawLevel)
			}
			config.Levels[algorithm] = int(level)
		}
	}
	if hasLegacyLevel {
		level, err := exactConfigInteger(values["level"])
		if err != nil || !validCompressionLevel("gzip", level) || !validCompressionLevel("br", level) {
			return compressionConf{}, invalidHTTPConfig("app.compression.level %v 非法", values["level"])
		}
		config.Levels["gzip"] = int(level)
		config.Levels["deflate"] = int(level)
		config.Levels["br"] = int(level)
		config.Levels["zstd"] = 2
	}
	return config, nil
}

func strictConfigMap(value interface{}, path string) (map[string]interface{}, error) {
	if value == nil {
		return map[string]interface{}{}, nil
	}
	result, ok := value.(map[string]interface{})
	if !ok {
		return nil, invalidHTTPConfig("%s 必须是对象，实际类型为 %T", path, value)
	}
	return result, nil
}

func rejectUnknownConfigKeys(values map[string]interface{}, path string, allowed map[string]bool) error {
	for key := range values {
		if !allowed[key] {
			return invalidHTTPConfig("%s 包含未知配置键 %q", path, key)
		}
	}
	return nil
}

func configString(values map[string]interface{}, key, defaultValue string) (string, error) {
	value, exists := values[key]
	if !exists {
		return defaultValue, nil
	}
	text, ok := value.(string)
	if !ok {
		return "", invalidHTTPConfig("配置 %s 必须是字符串，实际类型为 %T", key, value)
	}
	return strings.TrimSpace(text), nil
}

func configBool(values map[string]interface{}, key string, defaultValue bool) (bool, error) {
	value, exists := values[key]
	if !exists {
		return defaultValue, nil
	}
	parsed, ok := value.(bool)
	if !ok {
		return false, invalidHTTPConfig("配置 %s 必须是布尔值，实际类型为 %T", key, value)
	}
	return parsed, nil
}

func configInteger(values map[string]interface{}, key string, defaultValue, minimum, maximum int64) (int64, error) {
	value, exists := values[key]
	if !exists {
		return defaultValue, nil
	}
	parsed, err := exactConfigInteger(value)
	if err != nil || parsed < minimum || parsed > maximum {
		return 0, invalidHTTPConfig("配置 %s 必须是 [%d,%d] 内的整数，实际为 %v", key, minimum, maximum, value)
	}
	return parsed, nil
}

func exactConfigInteger(value interface{}) (int64, error) {
	switch typed := value.(type) {
	case int:
		return int64(typed), nil
	case int8:
		return int64(typed), nil
	case int16:
		return int64(typed), nil
	case int32:
		return int64(typed), nil
	case int64:
		return typed, nil
	case uint:
		if uint64(typed) <= math.MaxInt64 {
			return int64(typed), nil
		}
	case uint8:
		return int64(typed), nil
	case uint16:
		return int64(typed), nil
	case uint32:
		return int64(typed), nil
	case uint64:
		if typed <= math.MaxInt64 {
			return int64(typed), nil
		}
	case float32:
		return exactConfigFloatInteger(float64(typed))
	case float64:
		return exactConfigFloatInteger(typed)
	case json.Number:
		return strconv.ParseInt(typed.String(), 10, 64)
	case string:
		return strconv.ParseInt(strings.TrimSpace(typed), 10, 64)
	}
	return 0, errors.New("不是可表示的整数")
}

func exactConfigFloatInteger(value float64) (int64, error) {
	const maxInt64Exclusive = float64(uint64(1) << 63)
	if math.IsNaN(value) || math.IsInf(value, 0) || math.Trunc(value) != value || value < float64(math.MinInt64) || value >= maxInt64Exclusive {
		return 0, errors.New("浮点数不能无损转换为整数")
	}
	return int64(value), nil
}

func configDuration(values map[string]interface{}, key string, defaultValue time.Duration) (time.Duration, error) {
	milliseconds, err := configInteger(values, key, defaultValue.Milliseconds(), 1, (10 * time.Minute).Milliseconds())
	if err != nil {
		return 0, err
	}
	return time.Duration(milliseconds) * time.Millisecond, nil
}

func configStringList(values map[string]interface{}, key string, defaultValue []string) ([]string, error) {
	value, exists := values[key]
	if !exists {
		return append([]string(nil), defaultValue...), nil
	}
	switch typed := value.(type) {
	case []string:
		result := make([]string, len(typed))
		copy(result, typed)
		return validateNonEmptyStrings(result, key)
	case []interface{}:
		result := make([]string, 0, len(typed))
		for index, item := range typed {
			text, ok := item.(string)
			if !ok {
				return nil, invalidHTTPConfig("配置 %s 第 %d 项必须是字符串", key, index+1)
			}
			result = append(result, text)
		}
		return validateNonEmptyStrings(result, key)
	case string:
		return splitStrictConfigList(typed, key)
	default:
		return nil, invalidHTTPConfig("配置 %s 必须是字符串列表", key)
	}
}

func validateNonEmptyStrings(values []string, key string) ([]string, error) {
	result := make([]string, 0, len(values))
	for index, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			return nil, invalidHTTPConfig("配置 %s 第 %d 项不能为空", key, index+1)
		}
		result = append(result, value)
	}
	return result, nil
}

func splitStrictConfigList(value, key string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return []string{}, nil
	}
	return validateNonEmptyStrings(strings.Split(value, ","), key)
}

func compressionLevelMap(value interface{}) (map[string]interface{}, error) {
	switch typed := value.(type) {
	case map[string]interface{}:
		return typed, nil
	case map[string]int:
		result := make(map[string]interface{}, len(typed))
		for key, level := range typed {
			result[key] = level
		}
		return result, nil
	default:
		return nil, invalidHTTPConfig("app.compression.levels 必须是对象")
	}
}

func validCompressionLevel(algorithm string, level int64) bool {
	switch strings.ToLower(strings.TrimSpace(algorithm)) {
	case "gzip", "deflate":
		return level >= -2 && level <= 9
	case "br":
		return level >= 0 && level <= 11
	case "zstd":
		return level >= 1 && level <= 4
	default:
		return false
	}
}

func normalizeBindHost(host string) (string, bool) {
	if host == "" || strings.ContainsAny(host, "/\\@?#\x00\r\n\t ") {
		return "", false
	}
	if strings.ContainsAny(host, "[]") {
		if !strings.HasPrefix(host, "[") || !strings.HasSuffix(host, "]") {
			return "", false
		}
		inner := host[1 : len(host)-1]
		if inner == "" || strings.ContainsAny(inner, "[]") || !strings.Contains(inner, ":") || net.ParseIP(inner) == nil {
			return "", false
		}
		return inner, true
	}
	if net.ParseIP(host) != nil || isValidHostname(host) {
		return host, true
	}
	return "", false
}

func normalizeAllowedHosts(hosts []string) ([]string, error) {
	result := make([]string, 0, len(hosts))
	seen := make(map[string]bool)
	for _, rawHost := range hosts {
		host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rawHost), "."))
		if host == "*" {
			if !seen[host] {
				result = append(result, host)
				seen[host] = true
			}
			continue
		}
		wildcard := strings.HasPrefix(host, "*.")
		candidate := strings.TrimPrefix(host, "*.")
		normalized := normalizeHTTPHost(candidate)
		if normalized == "" {
			return nil, invalidHTTPConfig("allowed_hosts 项 %q 非法", rawHost)
		}
		if wildcard {
			host = "*." + normalized
		} else {
			host = normalized
		}
		if !seen[host] {
			result = append(result, host)
			seen[host] = true
		}
	}
	return result, nil
}

func isValidHostname(host string) bool {
	if host == "" || len(host) > 253 || strings.ContainsAny(host, ":/\\@?#\x00\r\n\t ") {
		return false
	}
	for _, label := range strings.Split(strings.ToLower(host), ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if !(char >= 'a' && char <= 'z') && !(char >= '0' && char <= '9') && char != '-' {
				return false
			}
		}
	}
	return true
}

// isAllowedHost 在配置白名单时校验 Host，防止 Host 伪造影响域名路由和绝对 URL。
func (h *Http) isAllowedHost(rawHost string) bool {
	return h.srvConf.allowsHost(normalizeHTTPHost(rawHost))
}

func (s *serverConf) allowsHost(host string) bool {
	if host == "" {
		return false
	}
	if len(s.AllowedHosts) == 0 {
		return true
	}
	for _, allowed := range s.AllowedHosts {
		switch {
		case allowed == "*":
			return true
		case strings.HasPrefix(allowed, "*."):
			base := strings.TrimPrefix(allowed, "*.")
			prefix, matches := strings.CutSuffix(host, "."+base)
			// Match the single-label wildcard used by X.509 DNS SANs.
			if matches && prefix != "" && !strings.Contains(prefix, ".") {
				return true
			}
		case host == allowed:
			return true
		}
	}
	return false
}

func normalizeHTTPHost(rawHost string) string {
	value := strings.TrimSpace(rawHost)
	if value == "" || strings.ContainsAny(value, "\x00\r\n\t ") {
		return ""
	}

	host := value
	if strings.HasPrefix(value, "[") {
		closingBracket := strings.IndexByte(value, ']')
		if closingBracket <= 1 {
			return ""
		}
		host = value[1:closingBracket]
		remainder := value[closingBracket+1:]
		if remainder != "" {
			if !strings.HasPrefix(remainder, ":") || !isValidHTTPPort(remainder[1:]) {
				return ""
			}
		}
		// 方括号只允许包裹 IPv6 字面量，拒绝多余括号和括号化 IPv4。
		ip := net.ParseIP(host)
		if ip == nil || ip.To4() != nil {
			return ""
		}
	} else {
		if strings.ContainsAny(value, "[]") || strings.Count(value, ":") > 1 {
			return ""
		}
		if parsedHost, port, hasPort := strings.Cut(value, ":"); hasPort {
			if !isValidHTTPPort(port) {
				return ""
			}
			host = parsedHost
		}
	}

	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return ""
	}
	if net.ParseIP(host) == nil && !isValidHostname(host) {
		return ""
	}
	return strings.ToLower(host)
}

// isValidHTTPPort 严格限制 Host 端口为可监听的十进制端口，拒绝服务名和溢出值。
func isValidHTTPPort(port string) bool {
	if port == "" {
		return false
	}
	for _, char := range port {
		if char < '0' || char > '9' {
			return false
		}
	}
	parsed, err := strconv.ParseUint(port, 10, 16)
	return err == nil && parsed > 0
}

func invalidHTTPConfig(format string, values ...interface{}) error {
	return fmt.Errorf("%w: %s", ErrInvalidHTTPConfig, fmt.Sprintf(format, values...))
}
