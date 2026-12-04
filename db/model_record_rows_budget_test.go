package db

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"testing"
	"time"
)

func TestModelRecordRowsAvoidCopiesWithoutTransformations(t *testing.T) {
	query := newModelScanQuery()
	const rowsPerPage = 64
	rows := make([]map[string]any, rowsPerPage)
	for index := range rows {
		rows[index] = map[string]any{
			"id": int64(index + 1), "name": "商品", "live": true, "price": 2.5,
			"payload": []byte{1, 2}, "created": time.Unix(0, 0), "note": nil,
		}
	}
	prepare := func() {
		mapped, raw, err := query.prepareRecordRows(rows, true)
		if err != nil || len(mapped) != rowsPerPage || len(raw) != rowsPerPage {
			t.Fatalf("准备模型行失败: %v", err)
		}
	}

	const child = "THINKGO_MODEL_RECORD_ROWS_ALLOC_CHILD"
	if os.Getenv(child) != "1" {
		// 主进程仍验证结果并记录常规覆盖率，分配计数只在独立进程中完成。
		prepare()
		binary, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		// AllocsPerRun 读取进程级分配计数；仅运行这个用例，避免计入其他测试的后台工作。
		command := exec.CommandContext(ctx, binary, "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
		// 只取消子进程退出后的 race 等待，不改变竞态检测或错误退出。
		command.Env = append(os.Environ(), child+"=1", "GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("隔离的模型行分配检查失败: %v\n%s", err, output)
		}
		t.Logf("%s", output)
		return
	}

	allocations := testing.AllocsPerRun(20, prepare)
	t.Logf("准备 %d 条无变换模型行分配 %.0f 次", rowsPerPage, allocations)
	if allocations != 0 {
		t.Fatalf("无变换的驱动标量行应直接交给模型扫描，实际分配 %.0f 次", allocations)
	}
}

func TestModelRecordRowsKeepOriginalValuesBeforeGetters(t *testing.T) {
	query := newModelScanQuery()
	if err := query.model.Getter("payload", func(value any, row map[string]any) any {
		row["id"] = int64(99)
		value.([]byte)[0] = 9
		return value
	}); err != nil {
		t.Fatal(err)
	}
	roots := []map[string]any{{"id": int64(7), "payload": []byte{1, 2}}}
	mapped, raw, err := query.prepareRecordRows(roots, true)
	if err != nil {
		t.Fatal(err)
	}
	if mapped[0]["id"] != int64(99) || mapped[0]["payload"].([]byte)[0] != 9 ||
		raw[0]["id"] != int64(7) || raw[0]["payload"].([]byte)[0] != 1 {
		t.Fatalf("获取器快照边界错误，模型行 %#v，数据库原值 %#v", mapped, raw)
	}
}

func TestModelRecordRowsValidateCustomDriverValues(t *testing.T) {
	query := newModelScanQuery()
	invalid := []map[string]any{{"id": int64(1)}, {"id": int64(2), "private": make(chan int)}}
	getterCalls := 0
	if err := query.model.Getter("id", func(value any, _ map[string]any) any {
		getterCalls++
		return value
	}); err != nil {
		t.Fatal(err)
	}
	for _, bindRecord := range []bool{true, false} {
		if _, _, err := query.prepareRecordRows(invalid, bindRecord); !errors.Is(err, ErrInvalidQuery) || getterCalls != 0 {
			t.Fatalf("绑定=%v 时应在获取器执行前拒绝无效驱动值，err=%v，获取器调用 %d 次", bindRecord, err, getterCalls)
		}
	}
}

func TestModelRecordRowsBudgetIncludesMapKeys(t *testing.T) {
	// 行占一个节点，每个非空字段包含键、接口和具体值三个节点。
	const fields = (maxDatabaseValueNodes-1)/3 + 1
	row := make(map[string]any, fields)
	for column := range fields {
		row[strconv.Itoa(column)] = int64(1)
	}
	if reusableModelRow(row) {
		t.Fatalf("%d 个标准字段超过原始映射的快照预算，必须走完整校验", fields)
	}
}
