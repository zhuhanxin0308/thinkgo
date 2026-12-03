package framework

import (
	"errors"
	"fmt"
)

// registerApplicationServiceProvider 在 Provider 生命周期内预留注册，回调成功后再发布新实例。
// 初始化阶段尚未开始时，新的 Provider 仍由常规应用初始化流程调度。
func (app *App) registerApplicationServiceProvider(candidate, previous *applicationServiceProvider, phaseHeld bool) (result error) {
	lifecycle := &app.providers
	lifecycle.lock.Lock()
	lifecycle.initializeLocked()
	// Boot 可以封闭新的外部注册，但必须让已经获准的初始化回调完成自己的同步依赖。
	admittedBootChild := phaseHeld && lifecycle.booting && !lifecycle.closing && !lifecycle.closed && !app.assemblyState().stopsAdmission()
	if !admittedBootChild && app.providerRegistrationClosedLocked() {
		lifecycle.lock.Unlock()
		return ErrProviderRegistrationClosed
	}
	var writes serviceBindingWrites
	var existing *providerRegistration
	if previous != nil {
		for _, registration := range lifecycle.providers {
			if registration.provider == previous {
				existing = registration
				break
			}
		}
		if existing == nil {
			lifecycle.lock.Unlock()
			return fmt.Errorf("%w: 应用服务 %T 缺少生命周期记录", ErrInvalidProvider, previous.service)
		}
		if lifecycle.initializing || existing.initializing {
			lifecycle.lock.Unlock()
			return fmt.Errorf("%w: 应用正在初始化，暂不能替换 %T", ErrApplicationServiceRegistrationInProgress, previous.service)
		}
		if previous.service == candidate.service {
			lifecycle.lock.Unlock()
			return nil
		}
	}
	if needsRegistrationMigration(candidate.service, previous != nil || lifecycle.initialized || phaseHeld) {
		lifecycle.lock.Unlock()
		return fmt.Errorf("%w: %T", ErrServiceRegistrationSessionRequired, candidate.service)
	}
	if previous == nil {
		// 先预留启动顺序，但在回调完成前不发布此 Provider。
		existing = &providerRegistration{provider: candidate}
		lifecycle.providers = append(lifecycle.providers, existing)
	}
	published := false
	awaitingPhase := false
	unlockPhase := false
	registered := false
	claimed := false
	lifecycle.registering++
	lifecycle.lock.Unlock()
	defer func() {
		lifecycle.lock.Lock()
		if previous == nil && !published {
			lifecycle.removeRegistrationLocked(existing)
		}
		if awaitingPhase {
			lifecycle.applicationPhases--
		} else {
			lifecycle.registering--
		}
		lifecycle.condition.Broadcast()
		lifecycle.lock.Unlock()
	}()

	defer func() {
		if claimed {
			candidate.base.settleRegistration(published)
		}
	}()

	// Once Register returns successfully, exactly one owner is responsible for Shutdown:
	// the published lifecycle record, or this deferred discard. Keep the phase lock and
	// registration admission until after discard, including Goexit and retryable rejection.
	defer func() {
		if unlockPhase {
			defer lifecycle.phaseMu.Unlock()
		}
		if registered && !published {
			result = errors.Join(result, safeProviderShutdown(candidate, app))
		}
	}()
	registerErr := candidate.resolveBase()
	if registerErr == nil {
		if base := candidate.base; base != nil {
			if err := base.claimApplication(app); err != nil {
				return err
			}
			claimed = true
		}
		registerErr = candidate.registerCandidate(app, phaseHeld, &writes)
	}
	if registerErr != nil {
		wrapped := fmt.Errorf("应用服务 %T 注册失败: %w", candidate.service, registerErr)
		if previous == nil {
			app.recordStartupError(wrapped)
		}
		return wrapped
	}
	registered = true
	if previous == nil {
		var err error
		published, err = app.publishApplicationService(candidate, previous, existing, false, writes)
		if err != nil {
			return err
		}
		if published {
			return nil
		}
	}

	// 首次初始化持有阶段锁时可能在等待外层 Register 回调。初始阶段的替换必须
	// 在转入阶段队列前取得锁，否则同步嵌套注册会让两者相互等待。
	lifecycle.lock.Lock()
	phaseLocked := previous != nil && !lifecycle.initialized
	if phaseLocked && !phaseHeld && !lifecycle.phaseMu.TryLock() {
		lifecycle.lock.Unlock()
		return fmt.Errorf("%w: 生命周期阶段正在执行，暂不能替换 %T", ErrApplicationServiceRegistrationInProgress, previous.service)
	}
	awaitingPhase = true
	lifecycle.registering--
	lifecycle.applicationPhases++
	lifecycle.condition.Broadcast()
	lifecycle.lock.Unlock()
	if !phaseLocked && !phaseHeld {
		lifecycle.phaseMu.Lock()
	}
	if !phaseHeld {
		unlockPhase = true
	}

	var err error
	published, err = app.publishApplicationService(candidate, previous, existing, false, writes)
	if err != nil {
		return err
	}
	if !published {
		if err := settleProviderPhase(func() error {
			return candidate.initializeCandidate(app, &writes)
		}, func(cause error) error {
			if cause == nil {
				return nil
			}
			failure := &lifecycleStageError{fmt.Sprintf("应用服务 %T 初始化失败", candidate.service), cause}
			// 先保存失败，延后 Shutdown 自身 Goexit 时也不能抹掉首次注册的启动故障。
			if previous == nil {
				lifecycle.lock.Lock()
				lifecycle.initializeErr = errors.Join(lifecycle.initializeErr, failure)
				lifecycle.lock.Unlock()
				app.recordStartupError(failure)
			}
			return failure
		}); err != nil {
			return err
		}
		published, err = app.publishApplicationService(candidate, previous, existing, true, writes)
		if err != nil {
			return err
		}
	}

	if previous != nil {
		if previous.base != nil {
			defer previous.base.settleRegistration(false)
		}
		if err := safeProviderShutdown(previous, app); err != nil {
			return fmt.Errorf("应用服务 %T 已替换，释放旧实例失败: %w", previous.service, err)
		}
	}
	return nil
}

// publishApplicationService 同时更新公开查询与生命周期记录，替换时沿用原启动位置。
// 返回 false 表示当前生命周期需要先初始化候选实例。
func (app *App) publishApplicationService(candidate, previous *applicationServiceProvider, existing *providerRegistration, initialized bool, writes serviceBindingWrites) (bool, error) {
	lifecycle := &app.providers
	lifecycle.lock.Lock()
	defer lifecycle.lock.Unlock()
	if !initialized && (lifecycle.initialized || existing.initialized) {
		return false, nil
	}
	app.applicationServiceMu.Lock()
	defer app.applicationServiceMu.Unlock()

	err := writes.commit(app, func() {
		identity, _ := identifyProvider(candidate)
		lifecycle.identities[identity] = struct{}{}
		existing.provider = candidate
		existing.registered = true
		existing.initialized = initialized
		if previous == nil {
			app.applicationServices = append(app.applicationServices, candidate)
			return
		}
		previousIdentity, _ := identifyProvider(previous)
		delete(lifecycle.identities, previousIdentity)
		for index, current := range app.applicationServices {
			if current == previous {
				app.applicationServices[index] = candidate
				break
			}
		}
	})
	return err == nil, err
}
