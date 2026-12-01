package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/configjson"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/snapshot"
)

const (
	// maxConfigCacheEntries 限制点路径缓存的最大条目数，避免动态查询键耗尽进程内存。
	maxConfigCacheEntries = 512
	// maxConfigFileBytes 限制单个 JSON 配置文件的最大字节数。
	maxConfigFileBytes = configjson.MaxFileBytes
	// maxConfigTotalBytes 限制一次批量加载配置文件的总字节数。
	maxConfigTotalBytes int64 = 64 * 1024 * 1024
	// maxConfigFileCount 限制一次批量加载的 JSON 文件数量。
	maxConfigFileCount = 1024
	// maxConfigDirectoryDepth 限制配置目录递归深度，避免意外扫描过深目录树。
	maxConfigDirectoryDepth = 8
	// maxConfigJSONDepth 限制 JSON 容器嵌套深度，避免解析过深数据消耗过多栈空间。
	maxConfigJSONDepth = snapshot.MaxDepth
)

var (
	// ErrConfigFileTooLarge 表示配置文件超过单文件大小限制。
	ErrConfigFileTooLarge = configjson.ErrFileTooLarge
	// ErrConfigTotalTooLarge 表示批量配置总大小超过限制。
	ErrConfigTotalTooLarge = errors.New("config files are too large")
	// ErrConfigFileCountExceeded 表示批量配置文件数量超过限制。
	ErrConfigFileCountExceeded = errors.New("too many config files")
	// ErrConfigDirectoryTooDeep 表示配置目录递归深度超过限制。
	ErrConfigDirectoryTooDeep = errors.New("config directory is too deep")
	// ErrConfigSymlinkNotAllowed 表示配置加载路径中出现符号链接。
	ErrConfigSymlinkNotAllowed = errors.New("config symlink is not allowed")
	// ErrConfigFileChanged 表示文件在检查与打开之间发生了替换。
	ErrConfigFileChanged = errors.New("config file changed during open")
	// ErrConfigDuplicateKey 表示同一 JSON 对象中存在重复键。
	ErrConfigDuplicateKey = configjson.ErrDuplicateKey
	// ErrConfigDuplicateNamespace 表示批量加载时出现重复的配置命名空间。
	ErrConfigDuplicateNamespace = errors.New("duplicate config namespace")
	// ErrConfigJSONTooDeep 表示 JSON 嵌套深度超过限制。
	ErrConfigJSONTooDeep = configjson.ErrTooDeep
	// ErrConfigInvalidPath 表示点路径包含空路径段。
	ErrConfigInvalidPath = errors.New("invalid config path")
	// ErrConfigUnsupportedValue 表示程序式配置值无法安全隔离。
	ErrConfigUnsupportedValue = errors.New("unsupported config snapshot value")
	// ErrConfigSnapshotNodeLimit 表示 Set 构建快照时耗尽节点预算，返回错误也匹配 ErrConfigUnsupportedValue。
	ErrConfigSnapshotNodeLimit = snapshot.ErrNodeLimit
	// ErrConfigInvalidNamespace 表示配置命名空间不是单一的安全路径段。
	ErrConfigInvalidNamespace = errors.New("invalid config namespace")
	// ErrConfigPermissionsTooOpen 表示 Unix 配置文件可被组或其他用户改写。
	ErrConfigPermissionsTooOpen = errors.New("config file permissions are too open")
)

// Config 管理应用配置，并为读取方提供隔离的快照。
type Config struct {
	config      map[string]interface{}
	revision    uint64
	lookupCache map[string]configLookupCacheEntry
	lookupKeys  []string
	lookupNext  int
	pathCache   map[string][]string
	pathKeys    []string
	pathNext    int
	lock        sync.RWMutex
}

// configLookupCacheEntry 缓存点路径查询结果，避免热点配置重复拆分与逐层遍历。
type configLookupCacheEntry struct {
	value interface{}
	found bool
}

// configFileCandidate 表示已经通过目录扫描限制的配置文件。
type configFileCandidate struct {
	path string
	name string
}

// NewConfig 创建一个新的配置管理器。
func NewConfig() *Config {
	return &Config{
		config:      make(map[string]interface{}),
		lookupCache: make(map[string]configLookupCacheEntry),
		pathCache:   make(map[string][]string),
	}
}

// Clone 返回与当前配置完全隔离的递归快照。
// 查询缓存属于实例内部状态，不会复制到新的工作副本。
func (c *Config) Clone() *Config {
	cloned := NewConfig()
	if c == nil {
		return cloned
	}
	c.lock.RLock()
	cloned.config = deepCopyMap(c.config)
	c.lock.RUnlock()
	return cloned
}

// ReplaceWithSnapshot 用输入配置的递归快照原子替换当前全部配置。
// 输入为 nil 时替换为空配置；调用完成后两者不共享可变集合。
func (c *Config) ReplaceWithSnapshot(snapshot *Config) {
	if c == nil {
		return
	}
	replacement := make(map[string]interface{})
	if snapshot != nil {
		replacement = snapshot.GetMap("")
	}
	c.lock.Lock()
	c.config = replacement
	c.invalidateLookupCacheLocked()
	c.lock.Unlock()
}

// Load 加载一个 JSON 配置文件到命名空间。
func (c *Config) Load(file string, name string) error {
	name, err := normalizeConfigNamespace(name)
	if err != nil {
		return err
	}
	remaining := int64(maxConfigFileBytes)
	data, err := loadConfigFile(file, &remaining)
	if err != nil {
		return err
	}

	c.lock.Lock()
	defer c.lock.Unlock()
	c.ensureInitializedLocked()

	c.mergeLoadedLocked(name, data)
	c.invalidateLookupCacheLocked()
	return nil
}

// mergeLoadedLocked 只接收本次文件解析独占的映射，按一级覆盖规则移交新值。
func (c *Config) mergeLoadedLocked(name string, data map[string]any) {
	dst := c.config
	if name != "" {
		existing, _ := c.config[name].(map[string]any)
		if existing == nil {
			c.config[name] = data
			return
		}
		dst = existing
	}
	maps.Copy(dst, data)
}

// loadConfigFile 读取并校验单个 JSON 配置文件，所有 I/O 都在配置锁外完成。
func loadConfigFile(file string, remaining *int64) (map[string]interface{}, error) {
	info, err := os.Lstat(file)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: %s", ErrConfigSymlinkNotAllowed, file)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("config path is not a regular file: %s", file)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%w: %s", ErrConfigPermissionsTooOpen, file)
	}
	if info.Size() > maxConfigFileBytes {
		return nil, fmt.Errorf("%w: %s", ErrConfigFileTooLarge, file)
	}

	// #nosec G304 -- 文件路径来自应用显式配置加载流程，且已先拒绝符号链接和非普通文件。
	opened, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer opened.Close()
	openedInfo, err := opened.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, openedInfo) {
		return nil, fmt.Errorf("%w: %s", ErrConfigFileChanged, file)
	}

	// 目录元数据只用于保守预检，实际打开的文件版本按读取字节结算批次余额。
	limit := min(maxConfigFileBytes, *remaining)
	content, err := io.ReadAll(io.LimitReader(opened, limit+1))
	if err != nil {
		return nil, err
	}
	size := int64(len(content))
	if size > maxConfigFileBytes {
		return nil, fmt.Errorf("%w: %s", ErrConfigFileTooLarge, file)
	}
	if size > *remaining {
		return nil, fmt.Errorf("%w: %s", ErrConfigTotalTooLarge, file)
	}
	*remaining -= size
	return decodeConfigJSON(content)
}

// decodeConfigJSON 与缓存发布使用相同的字节、深度和键唯一性检查。
func decodeConfigJSON(content []byte) (map[string]interface{}, error) {
	return configjson.ReadFile(content)
}

// Get 使用点路径读取配置；可变值始终在锁内生成递归快照。
func (c *Config) Get(name string, def ...interface{}) interface{} {
	value, found := c.lookupValue(name)
	// 空根即使没有键也返回根快照，只有缺失的普通路径使用默认值。
	if !found && value == nil && len(def) > 0 {
		return def[0]
	}
	return value
}

// lookupValue 在同一快照中读取值和存在性，区分缺失、显式 nil 及空配置根。
func (c *Config) lookupValue(name string) (interface{}, bool) {
	if strings.TrimSpace(name) == "" {
		c.lock.RLock()
		defer c.lock.RUnlock()
		return deepCopyValue(c.config), len(c.config) > 0
	}
	name, ok := normalizeConfigPath(name)
	if !ok {
		return nil, false
	}

	c.lock.RLock()
	if !strings.Contains(name, ".") {
		if v, exists := c.config[name]; exists {
			value := deepCopyValue(v)
			c.lock.RUnlock()
			return value, true
		}
		c.lock.RUnlock()
		return nil, false
	}
	if cached, exists := c.lookupCache[name]; exists {
		value := deepCopyValue(cached.value)
		c.lock.RUnlock()
		return value, cached.found
	}
	c.lock.RUnlock()

	c.lock.Lock()
	defer c.lock.Unlock()
	c.ensureInitializedLocked()

	if cached, exists := c.lookupCache[name]; exists {
		return deepCopyValue(cached.value), cached.found
	}

	parts := c.getPathPartsLocked(name)
	value, found := c.resolvePathLocked(parts)
	c.storeLookupCacheLocked(name, configLookupCacheEntry{
		value: value,
		found: found,
	})
	return deepCopyValue(value), found
}

// GetString 安全读取字符串配置，类型不符或不存在时返回默认值。
func (c *Config) GetString(name string, def ...string) string {
	fallback := ""
	if len(def) > 0 {
		fallback = def[0]
	}
	if v, ok := c.Get(name).(string); ok {
		return v
	}
	return fallback
}

// GetBool 安全读取布尔配置，兼容 true、false、1 和 0 的字符串写法。
func (c *Config) GetBool(name string, def ...bool) bool {
	fallback := false
	if len(def) > 0 {
		fallback = def[0]
	}
	raw, found := c.lookupValue(name)
	if !found {
		return fallback
	}
	value, err := configBoolValue(name, raw)
	if err != nil {
		return fallback
	}
	return value
}

// GetBoolStrict 读取布尔配置并报告非法类型或非法字符串。
func (c *Config) GetBoolStrict(name string) (bool, error) {
	value, found := c.lookupValue(name)
	if !found {
		return false, nil
	}
	return configBoolValue(name, value)
}

func configBoolValue(name string, raw interface{}) (bool, error) {
	switch value := raw.(type) {
	case bool:
		return value, nil
	case nil:
		return false, nil
	case string:
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "true", "1":
			return true, nil
		case "false", "0":
			return false, nil
		default:
			return false, fmt.Errorf("config %s must be a boolean", name)
		}
	default:
		return false, fmt.Errorf("config %s must be a boolean", name)
	}
}

// GetInt 安全读取整数配置，非法类型、溢出或小数会返回默认值。
func (c *Config) GetInt(name string, def ...int) int {
	fallback := 0
	if len(def) > 0 {
		fallback = def[0]
	}
	raw, found := c.lookupValue(name)
	if !found {
		return fallback
	}
	value, err := configIntValue(name, raw)
	if err != nil {
		return fallback
	}
	return value
}

// GetIntStrict 读取整数配置并检查范围、NaN、无穷大和小数。
func (c *Config) GetIntStrict(name string) (int, error) {
	value, found := c.lookupValue(name)
	if !found {
		return 0, nil
	}
	return configIntValue(name, value)
}

func configIntValue(name string, value interface{}) (int, error) {
	if value == nil {
		return 0, nil
	}
	converted, ok := configValueToInt(value)
	if !ok {
		return 0, fmt.Errorf("config %s must be an integer", name)
	}
	return converted, nil
}

// configValueToInt 将常见整数类型安全转换为 int。
func configValueToInt(value interface{}) (int, bool) {
	minimum := int64(-int64(^uint(0)>>1) - 1)
	maximum := int64(^uint(0) >> 1)
	maximumUnsigned := uint64(^uint(0) >> 1)
	if number, ok := value.(json.Number); ok {
		return configNumberToInt(number, minimum, maximum)
	}
	reflected := reflect.ValueOf(value)

	switch reflected.Kind() {
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		integer := reflected.Int()
		if integer < minimum || integer > maximum {
			return 0, false
		}
		return int(integer), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		unsigned := reflected.Uint()
		if unsigned > maximumUnsigned {
			return 0, false
		}
		return int(unsigned), true
	case reflect.Float32, reflect.Float64:
		floating := reflected.Float()
		if math.IsNaN(floating) || math.IsInf(floating, 0) || math.Trunc(floating) != floating || floating < float64(minimum) || floating >= float64(maximum)+1 {
			return 0, false
		}
		return int(floating), true
	default:
		return 0, false
	}
}

// GetMap 安全读取 map 配置并返回独立快照；类型不符时返回非 nil 空 map。
func (c *Config) GetMap(name string) map[string]interface{} {
	if v, ok := c.Get(name).(map[string]interface{}); ok {
		return v
	}
	return make(map[string]interface{})
}

// GetMapCopy 保留兼容名称；GetMap 已经具备同样的递归快照语义。
func (c *Config) GetMapCopy(name string) map[string]interface{} {
	return c.GetMap(name)
}

// deepCopyMap 递归深拷贝配置 map，隔离嵌套 map、slice 和 array。
func deepCopyMap(src map[string]interface{}) map[string]interface{} {
	dst := make(map[string]interface{}, len(src))
	for key, value := range src {
		dst[key] = deepCopyValue(value)
	}
	return dst
}

// deepCopyValue 深拷贝配置中的常见 JSON 值类型；标量值直接返回。
func deepCopyValue(value interface{}) interface{} {
	switch typed := value.(type) {
	case map[string]interface{}:
		if typed == nil {
			return typed
		}
		return deepCopyMap(typed)
	case map[string]string:
		return maps.Clone(typed)
	case []interface{}:
		if typed == nil {
			return typed
		}
		cloned := make([]interface{}, len(typed))
		for index, item := range typed {
			cloned[index] = deepCopyValue(item)
		}
		return cloned
	case []string:
		return slices.Clone(typed)
	case []int:
		return slices.Clone(typed)
	case []int64:
		return slices.Clone(typed)
	case []float64:
		return slices.Clone(typed)
	case []bool:
		return slices.Clone(typed)
	default:
		cloned, err := snapshot.CopyAt(value, 0, nil)
		if err != nil {
			// 写入边界已拒绝不可复制的值，内部快照必须保持此约束。
			panic(err)
		}
		return cloned
	}
}

// Set 设置一个点路径配置值，并返回路径或输入值校验错误。
// 对无法隔离的锁、资源状态和重叠存储视图，返回 ErrConfigUnsupportedValue。
func (c *Config) Set(name string, value interface{}) error {
	name, ok := normalizeConfigPath(name)
	if !ok {
		return ErrConfigInvalidPath
	}
	normalized, err := normalizeConfigInputValue(value, 0, "$")
	if err != nil {
		return err
	}

	c.lock.Lock()
	defer c.lock.Unlock()
	c.ensureInitializedLocked()

	if !strings.Contains(name, ".") {
		c.config[name] = normalized
		c.invalidateLookupCacheLocked()
		return nil
	}

	parts := strings.Split(name, ".")
	current := c.config
	for index, part := range parts {
		if index == len(parts)-1 {
			current[part] = normalized
			c.invalidateLookupCacheLocked()
			return nil
		}

		if nested, exists := current[part]; exists {
			if nestedMap, mapOK := nested.(map[string]interface{}); mapOK && nestedMap != nil {
				current = nestedMap
				continue
			}
		}
		replacement := make(map[string]interface{})
		current[part] = replacement
		current = replacement
	}
	return nil
}

// Has 检查配置路径是否存在，即使该路径显式配置为 nil 也返回 true。
func (c *Config) Has(name string) bool {
	rawName := strings.TrimSpace(name)
	if rawName == "" {
		c.lock.RLock()
		defer c.lock.RUnlock()
		return len(c.config) > 0
	}
	name, ok := normalizeConfigPath(rawName)
	if !ok {
		return false
	}

	c.lock.RLock()
	defer c.lock.RUnlock()
	_, found := c.resolvePathLocked(strings.Split(name, "."))
	return found
}

// LoadAll 原子加载目录中的全部 JSON 配置文件。
func (c *Config) LoadAll(dir string) error {
	root, err := filepath.Abs(filepath.Clean(dir))
	if err != nil {
		return err
	}
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: %s", ErrConfigSymlinkNotAllowed, root)
	}
	if !rootInfo.IsDir() {
		return fmt.Errorf("config path is not a directory: %s", root)
	}

	candidates := make([]configFileCandidate, 0)
	namespaces := make(map[string]string)
	var totalBytes int64
	err = filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: %s", ErrConfigSymlinkNotAllowed, path)
		}
		if info.IsDir() {
			if path != root && configDirectoryDepth(root, path) > maxConfigDirectoryDepth {
				return fmt.Errorf("%w: %s", ErrConfigDirectoryTooDeep, path)
			}
			return nil
		}
		if !info.Mode().IsRegular() || !strings.EqualFold(filepath.Ext(path), ".json") {
			return nil
		}
		if len(candidates) >= maxConfigFileCount {
			return ErrConfigFileCountExceeded
		}
		if info.Size() > maxConfigFileBytes {
			return fmt.Errorf("%w: %s", ErrConfigFileTooLarge, path)
		}
		totalBytes += info.Size()
		if totalBytes > maxConfigTotalBytes {
			return fmt.Errorf("%w: %s", ErrConfigTotalTooLarge, path)
		}

		filename := filepath.Base(path)
		rawName := strings.TrimSuffix(filename, filepath.Ext(filename))
		if strings.TrimSpace(rawName) == "" {
			return fmt.Errorf("%w: %q", ErrConfigInvalidNamespace, filename)
		}
		name, namespaceErr := normalizeConfigNamespace(rawName)
		if namespaceErr != nil {
			return fmt.Errorf("%w: %s", namespaceErr, path)
		}
		if previous, exists := namespaces[name]; exists {
			return fmt.Errorf("%w: %s and %s", ErrConfigDuplicateNamespace, previous, path)
		}
		namespaces[name] = path
		candidates = append(candidates, configFileCandidate{path: path, name: name})
		return nil
	})
	if err != nil {
		return err
	}

	sort.Slice(candidates, func(left, right int) bool {
		return candidates[left].path < candidates[right].path
	})
	return c.loadCandidates(candidates, maxConfigTotalBytes)
}

// loadCandidates 在锁外完成整批读取与校验，只在所有文件成功后发布。
func (c *Config) loadCandidates(candidates []configFileCandidate, remaining int64) error {
	loaded := make([]map[string]interface{}, len(candidates))
	for index, candidate := range candidates {
		var err error
		loaded[index], err = loadConfigFile(candidate.path, &remaining)
		if err != nil {
			return fmt.Errorf("load config %s failed: %w", candidate.path, err)
		}
	}

	c.lock.Lock()
	defer c.lock.Unlock()
	c.ensureInitializedLocked()
	for index, candidate := range candidates {
		c.mergeLoadedLocked(candidate.name, loaded[index])
	}
	c.invalidateLookupCacheLocked()
	return nil
}

// configDirectoryDepth 返回目录相对于配置根目录的层数。
func configDirectoryDepth(root, path string) int {
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == "." {
		return 0
	}
	depth := 0
	for _, part := range strings.Split(relative, string(os.PathSeparator)) {
		if part != "" && part != "." {
			depth++
		}
	}
	return depth
}

// normalizeConfigPath 统一点路径大小写并拒绝空路径段。
func normalizeConfigPath(name string) (string, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "", false
	}
	parts := strings.Split(name, ".")
	for index, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return "", false
		}
		parts[index] = part
	}
	return strings.Join(parts, "."), true
}

// normalizeConfigNamespace 统一命名空间大小写，并拒绝会破坏点路径语义的字符。
func normalizeConfigNamespace(name string) (string, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "" {
		return "", nil
	}
	if strings.ContainsAny(name, ".\\/") {
		return "", fmt.Errorf("%w: %q", ErrConfigInvalidNamespace, name)
	}
	for _, character := range name {
		if unicode.IsControl(character) {
			return "", fmt.Errorf("%w: %q", ErrConfigInvalidNamespace, name)
		}
	}
	return name, nil
}

type dynamicSliceVisit struct {
	pointer  uintptr
	length   int
	capacity int
}

type configInputNormalizer struct {
	spans        snapshot.Spans
	activeMaps   map[uintptr]struct{}
	activeSlices map[dynamicSliceVisit]struct{}
	remaining    int
}

// normalizeConfigInputValue 规范化 Set 写入的动态 map，并为调用方隔离嵌套集合。
func normalizeConfigInputValue(value interface{}, depth int, path string) (interface{}, error) {
	normalizer := configInputNormalizer{remaining: snapshot.MaxNodes}
	normalized, err := normalizer.normalize(value, depth, path)
	if err != nil {
		return nil, err
	}
	err = normalizer.spans.Validate()
	runtime.KeepAlive(value)
	if err != nil {
		return nil, fmt.Errorf("%w at %s: %w", ErrConfigUnsupportedValue, path, err)
	}
	return normalized, nil
}

func (normalizer *configInputNormalizer) normalize(value interface{}, depth int, path string) (interface{}, error) {
	if err := snapshot.CheckBudget(&normalizer.remaining, 1); err != nil {
		return nil, fmt.Errorf("%w at %s: %w", ErrConfigUnsupportedValue, path, err)
	}
	// 动态容器在本层记账，其他值（含 nil）交给反射复制入口记账。
	switch typed := value.(type) {
	case map[string]interface{}:
		normalizer.remaining--
		if typed == nil {
			if depth > maxConfigJSONDepth {
				return nil, fmt.Errorf("%w at %s", ErrConfigJSONTooDeep, path)
			}
			return typed, nil
		}
		pointer := reflect.ValueOf(typed).Pointer()
		if _, active := normalizer.activeMaps[pointer]; active {
			return nil, fmt.Errorf("%w at %s: map[string]interface {} 含有循环引用", ErrConfigUnsupportedValue, path)
		}
		if depth > maxConfigJSONDepth {
			return nil, fmt.Errorf("%w at %s", ErrConfigJSONTooDeep, path)
		}
		if err := snapshot.CheckBudget(&normalizer.remaining, len(typed)); err != nil {
			return nil, fmt.Errorf("%w at %s: %w", ErrConfigUnsupportedValue, path, err)
		}
		if normalizer.activeMaps == nil {
			normalizer.activeMaps = make(map[uintptr]struct{})
		}
		normalizer.activeMaps[pointer] = struct{}{}
		defer delete(normalizer.activeMaps, pointer)

		result := make(map[string]interface{}, len(typed))
		for key, item := range typed {
			canonicalKey := strings.ToLower(key)
			if _, exists := result[canonicalKey]; exists {
				return nil, fmt.Errorf("%w at %s.%s", ErrConfigDuplicateKey, path, key)
			}
			normalized, err := normalizer.normalize(item, depth+1, path+"."+key)
			if err != nil {
				return nil, err
			}
			result[canonicalKey] = normalized
		}
		return result, nil
	case []interface{}:
		normalizer.remaining--
		if typed == nil {
			if depth > maxConfigJSONDepth {
				return nil, fmt.Errorf("%w at %s", ErrConfigJSONTooDeep, path)
			}
			return typed, nil
		}
		reflected := reflect.ValueOf(typed)
		if len(typed) > 0 {
			visit := dynamicSliceVisit{pointer: reflected.Pointer(), length: len(typed), capacity: cap(typed)}
			if _, active := normalizer.activeSlices[visit]; active {
				return nil, fmt.Errorf("%w at %s: []interface {} 含有循环引用", ErrConfigUnsupportedValue, path)
			}
			if depth > maxConfigJSONDepth {
				return nil, fmt.Errorf("%w at %s", ErrConfigJSONTooDeep, path)
			}
			if err := snapshot.CheckBudget(&normalizer.remaining, len(typed)); err != nil {
				return nil, fmt.Errorf("%w at %s: %w", ErrConfigUnsupportedValue, path, err)
			}
			normalizer.spans.Record(reflected)
			if normalizer.activeSlices == nil {
				normalizer.activeSlices = make(map[dynamicSliceVisit]struct{})
			}
			normalizer.activeSlices[visit] = struct{}{}
			defer delete(normalizer.activeSlices, visit)

			result := make([]interface{}, len(typed))
			for index, item := range typed {
				normalized, err := normalizer.normalize(item, depth+1, fmt.Sprintf("%s[%d]", path, index))
				if err != nil {
					return nil, err
				}
				result[index] = normalized
			}
			return result, nil
		}
		if depth > maxConfigJSONDepth {
			return nil, fmt.Errorf("%w at %s", ErrConfigJSONTooDeep, path)
		}
		normalizer.spans.Record(reflected)
		return make([]interface{}, 0), nil
	default:
		copied, err := snapshot.CopyAtWithBudget(value, depth, &normalizer.spans, &normalizer.remaining)
		if err != nil {
			return nil, fmt.Errorf("%w at %s: %w", ErrConfigUnsupportedValue, path, err)
		}
		return copied, nil
	}
}

// ensureInitializedLocked 保证 Config 零值在持有写锁时也具备完整内部存储。
func (c *Config) ensureInitializedLocked() {
	if c.config == nil {
		c.config = make(map[string]interface{})
	}
	if c.lookupCache == nil {
		c.lookupCache = make(map[string]configLookupCacheEntry)
	}
	if c.pathCache == nil {
		c.pathCache = make(map[string][]string)
	}
}

// getPathPartsLocked 返回点路径的拆分结果，并缓存热点路径的分段信息。
func (c *Config) getPathPartsLocked(name string) []string {
	if parts, ok := c.pathCache[name]; ok {
		return parts
	}

	parts := strings.Split(name, ".")
	enqueueConfigCacheKey(c.pathCache, &c.pathKeys, &c.pathNext, name)
	c.pathCache[name] = parts
	return parts
}

// storeLookupCacheLocked 写入点路径解析结果，并淘汰最早条目以保持缓存有界。
func (c *Config) storeLookupCacheLocked(name string, entry configLookupCacheEntry) {
	c.ensureInitializedLocked()
	if _, exists := c.lookupCache[name]; !exists {
		enqueueConfigCacheKey(c.lookupCache, &c.lookupKeys, &c.lookupNext, name)
	}
	c.lookupCache[name] = entry
}

// enqueueConfigCacheKey 用固定容量的环形队列淘汰最早加入的条目。
func enqueueConfigCacheKey[V any](cache map[string]V, keys *[]string, next *int, name string) {
	if len(*keys) < maxConfigCacheEntries {
		*keys = append(*keys, name)
		return
	}
	delete(cache, (*keys)[*next])
	(*keys)[*next] = name
	*next = (*next + 1) % maxConfigCacheEntries
}

// resolvePathLocked 逐层解析点路径，调用方必须持有读锁或写锁。
func (c *Config) resolvePathLocked(parts []string) (interface{}, bool) {
	var current interface{} = c.config
	for _, part := range parts {
		m, ok := current.(map[string]interface{})
		if !ok {
			return nil, false
		}

		next, ok := m[part]
		if !ok {
			return nil, false
		}
		current = next
	}
	return current, true
}

// invalidateLookupCacheLocked 在配置发生变化后清空旧查询缓存。
func (c *Config) invalidateLookupCacheLocked() {
	c.revision++
	c.lookupCache = make(map[string]configLookupCacheEntry)
	c.lookupKeys = nil
	c.lookupNext = 0
}
