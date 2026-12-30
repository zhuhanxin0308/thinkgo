package cacheconfig

import (
	"errors"
	"fmt"
	"sort"

	"github.com/zhuhanxin0308/thinkgo/v3/cache"
	cacheDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver"
	redisDriver "github.com/zhuhanxin0308/thinkgo/v3/cache/driver/redis"
)

// New 先完整校验全部 store，再创建驱动并注册默认别名，避免错误配置静默回退。
func New(basePath, runtimePath string, rawConfig map[string]interface{}) (*cache.Cache, error) {
	defaultStore, specs, err := parseConfig(basePath, runtimePath, rawConfig)
	if err != nil {
		return nil, err
	}

	// Redis 构造不发起网络请求，优先创建可让其严格配置错误在文件目录创建前返回。
	sort.SliceStable(specs, func(left, right int) bool {
		leftRank := driverCreationRank(specs[left].driverType)
		rightRank := driverCreationRank(specs[right].driverType)
		if leftRank != rightRank {
			return leftRank < rightRank
		}
		return specs[left].name < specs[right].name
	})
	drivers := make(map[string]cache.Driver, len(specs))
	for _, spec := range specs {
		if spec.driverType == "file" && spec.confineToRuntime {
			if pathErr := validatePathWithinRuntime(runtimePath, spec.path); pathErr != nil {
				return nil, errors.Join(
					fmt.Errorf("创建缓存 store %q 失败: %w", spec.name, pathErr),
					closeDrivers(drivers),
				)
			}
		}
		driver, createErr := createDriver(spec)
		if createErr != nil {
			return nil, errors.Join(
				fmt.Errorf("创建缓存 store %q 失败: %w", spec.name, createErr),
				closeDrivers(drivers),
			)
		}
		drivers[spec.name] = driver
		if spec.driverType == "file" && spec.confineToRuntime {
			if pathErr := validateDriverPathWithinRuntime(runtimePath, driver); pathErr != nil {
				return nil, errors.Join(
					fmt.Errorf("创建缓存 store %q 失败: %w", spec.name, pathErr),
					closeDrivers(drivers),
				)
			}
		}
	}
	return registerStores(defaultStore, specs, drivers)
}

func registerStores(defaultStore string, specs []storeSpec, drivers map[string]cache.Driver) (manager *cache.Cache, err error) {
	// 全部注册成功后才移交所有权。失败时按创建清单回收，既覆盖未注册项，也避免重复关闭默认别名。
	defer func() {
		if err != nil {
			err = errors.Join(err, closeDrivers(drivers))
		}
	}()
	manager = cache.NewCache(nil, drivers[defaultStore])
	optionsByName := make(map[string]cache.StoreOptions, len(specs))
	for _, spec := range specs {
		optionsByName[spec.name] = cache.StoreOptions{Expire: spec.expire}
	}
	if err = manager.ConfigureStore(defaultStoreAlias, optionsByName[defaultStore]); err != nil {
		return nil, fmt.Errorf("配置默认缓存 store %q 失败: %w", defaultStore, err)
	}
	names := make([]string, 0, len(drivers))
	for name := range drivers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err = manager.RegisterStore(name, drivers[name]); err != nil {
			return nil, fmt.Errorf("注册缓存 store %q 失败: %w", name, err)
		}
		if err = manager.ConfigureStore(name, optionsByName[name]); err != nil {
			return nil, fmt.Errorf("配置缓存 store %q 失败: %w", name, err)
		}
	}
	return manager, nil
}

func driverCreationRank(driverType string) int {
	if driverType == "file" {
		return 1
	}
	return 0
}

func createDriver(spec storeSpec) (cache.Driver, error) {
	var (
		driver cache.Driver
		err    error
	)
	switch spec.driverType {
	case "memory":
		if spec.memoryBudget != nil {
			driver, err = cacheDriver.NewMemoryWithBudget(*spec.memoryBudget)
		} else {
			driver, err = cacheDriver.NewMemoryWithMaxEntries(spec.maxMemoryEntries)
		}
	case "file":
		driver, err = cacheDriver.NewFile(spec.path)
	case "redis":
		if err := validateRedisNamespacePrefix(spec.prefix); err != nil {
			return nil, err
		}
		redisConfig := make(map[string]interface{}, len(spec.redisConfig))
		for key, value := range spec.redisConfig {
			redisConfig[key] = value
		}
		// 完整逻辑前缀由 NamespaceDriver 编码；底层不再拼接未编码前缀。
		// ClearPrefix 仍接收非空的完整物理 namespace，不需要全库清理授权。
		redisConfig["prefix"] = ""
		driver, err = redisDriver.NewRedis(redisConfig)
	default:
		return nil, fmt.Errorf("不支持的缓存驱动 %q", spec.driverType)
	}
	if err != nil {
		return nil, err
	}
	wrapped, err := cache.NewNamespaceDriver(driver, spec.prefix, spec.tagPrefix)
	if err != nil {
		return nil, errors.Join(err, closeDriver(driver))
	}
	return wrapped, nil
}

func closeDrivers(drivers map[string]cache.Driver) error {
	var resultErr error
	for name, driver := range drivers {
		if err := closeDriver(driver); err != nil {
			resultErr = errors.Join(resultErr, fmt.Errorf("关闭缓存 store %q 失败: %w", name, err))
		}
	}
	return resultErr
}

func closeDriver(driver cache.Driver) error {
	if closer, ok := driver.(interface{ Close() error }); ok {
		return closer.Close()
	}
	return nil
}
