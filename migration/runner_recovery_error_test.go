package migration

import (
	"context"
	"errors"
	"slices"
	"testing"
)

const (
	firstRecoveryName  = "202612010001_first"
	secondRecoveryName = "202612010002_second"
)

func recoveryRegistry(t *testing.T) *Registry {
	t.Helper()
	registry := NewRegistry()
	for _, name := range []string{firstRecoveryName, secondRecoveryName} {
		if err := registry.Register(mustMigration(t, name, firstChecksum)); err != nil {
			t.Fatal(err)
		}
	}
	return registry
}

func assertRecoveryStage(t *testing.T, err error, resolution RecoveryResolution, confirmed bool) {
	t.Helper()
	var stage *RecoveryError
	if !errors.As(err, &stage) || stage.Name != firstRecoveryName || stage.Resolution != resolution || stage.CommitConfirmed() != confirmed {
		t.Errorf("目标恢复后必须区分后续错误和实际提交，期望确认=%t，得到 %v", confirmed, err)
	}
}

type recoveryOuterStore struct {
	*coordinatedMigrationStore
	rollback bool
}

func (s recoveryOuterStore) WithMigrationLock(ctx context.Context, callback func(Store) error) error {
	return s.coordinatedMigrationStore.WithMigrationLock(ctx, func(bound Store) error {
		history, journal := slices.Clone(s.state.history), slices.Clone(s.state.journal)
		err := callback(bound)
		if err != nil && s.rollback {
			s.state.history, s.state.journal = history, journal
		}
		return err
	})
}

func TestRecoveryDoesNotInferOpaqueCommitFromTargetSuccess(t *testing.T) {
	for _, rollback := range []bool{true, false} {
		state := &coordinatedMigrationState{}
		for _, name := range []string{firstRecoveryName, secondRecoveryName} {
			state.journal = append(state.journal, JournalEntry{
				Name: name, Checksum: firstChecksum, Batch: 1,
				Operation: JournalOperationApply, State: JournalFailed, FencingToken: 1,
			})
		}
		store := recoveryOuterStore{coordinatedMigrationStore: &coordinatedMigrationStore{state}, rollback: rollback}
		runner, err := NewRunner(recoveryRegistry(t), store)
		if err != nil {
			t.Fatal(err)
		}
		err = runner.ResolveDirty(t.Context(), firstRecoveryName, RecoveryMarkApplied)
		if !errors.Is(err, ErrMigrationDirty) {
			t.Fatalf("其余 dirty 迁移仍应阻断执行: %v", err)
		}
		assertRecoveryStage(t, err, RecoveryMarkApplied, false)
		if applied := len(state.history) == 1 && state.journal[0].State == JournalApplied; applied == rollback {
			t.Fatalf("外部存储的实际提交状态不符合设定: rollback=%t history=%v journal=%v", rollback, state.history, state.journal)
		}
	}
}
