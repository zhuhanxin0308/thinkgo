package db

import (
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/db/builder"
)

type observedPacketBuilder struct {
	*builder.Mysql
	builds int
}

func (b *observedPacketBuilder) InsertBatch(table string, fields []string, rows []map[string]any) (string, []any) {
	b.builds++
	return buildBatchInsertStatement(b.Mysql, table, fields, rows)
}

func TestInsertAllReusesFittingStatement(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		conn, recorder := newRecordingHardeningSQLConnection(t)
		builder := &observedPacketBuilder{Mysql: builder.NewMysql(1 << 20)}
		conn.Builder = builder
		database := NewDB(conn)
		insert := func(q *Query) error {
			n, err := q.InsertAll([]map[string]any{{"id": int64(1), "name": "A"}, {"id": int64(2), "name": "B"}})
			if n != 2 {
				t.Errorf("影响行数为 %d", n)
			}
			return err
		}
		var err error
		if explicit {
			err = database.TransactionContext(t.Context(), func(tx *Tx) error { return insert(tx.Table("items")) })
		} else {
			err = insert(database.Table("items"))
		}
		if err != nil || builder.builds != 1 || recorder.recordedExecCount() != 1 || (recorder.recordedBeginCount() == 1) != explicit {
			t.Fatalf("显式事务=%t，构建=%d，执行=%d，错误=%v", explicit, builder.builds, recorder.recordedExecCount(), err)
		}
	}
}

func BenchmarkInsertAllFittingPacket(b *testing.B) {
	conn, _ := newRecordingHardeningSQLConnection(b)
	conn.Builder = builder.NewMysql(8 << 20)
	query := NewDB(conn).Table("items")
	rows := make([]map[string]any, 512)
	for i := range rows {
		rows[i] = map[string]any{"id": int64(i), "price": int64(1024), "count": int64(9950), "weight": int64(42)}
	}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := query.InsertAll(rows); err != nil {
			b.Fatal(err)
		}
	}
}
