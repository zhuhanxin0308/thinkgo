//go:build cgo

package framework

import (
	"errors"
	"fmt"
	"github.com/zhuhanxin0308/thinkgo/v3/db"
	"github.com/zhuhanxin0308/thinkgo/v3/db/connector"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Share one process-wide connector type and the same logical connection name,
// not a database handle. Even closing one application must not stop the other.
func TestAppsIsolateSameNamedSQLiteConnections(t *testing.T) {
	driver := registerInitializationExitConnector(t, func(c db.Config) (db.Connection, error) {
		c.Type = "sqlite"
		return (&connector.Sqlite{}).Connect(c)
	})
	newStore := func() (*App, *db.DB) {
		base := t.TempDir()
		writeTestAppConfigFiles(t, base)
		cfg := fmt.Sprintf(`{"default":"primary","connections":{"primary":{"type":%q,"database":":memory:"}}}`, driver)
		if err := os.WriteFile(filepath.Join(base, "config", "database.json"), []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		app := NewApp(base)
		t.Cleanup(func() {
			if err := app.Close(); err != nil {
				t.Error(err)
			}
		})
		if err := app.Initialize(); err != nil {
			t.Fatal(err)
		}
		d, err := app.DBManager().Connection("primary")
		if err != nil {
			t.Fatal(err)
		}
		if app.DB() != d {
			t.Fatal("default facade did not use the app's named connection")
		}
		return app, d
	}
	first, a := newStore()
	second, b := newStore()
	if first.DBManager() == second.DBManager() || a == b {
		t.Fatal("same logical name unexpectedly shared DB state across applications")
	}
	add := func(d *db.DB, value string) {
		t.Helper()
		if _, err := d.ExecuteContext(t.Context(), "INSERT INTO records (label) VALUES (?)", value); err != nil {
			t.Fatal(err)
		}
	}
	labels := func(d *db.DB) []string {
		t.Helper()
		rows, err := d.QueryContext(t.Context(), "SELECT label FROM records ORDER BY label")
		if err != nil {
			t.Fatal(err)
		}
		values := make([]string, 0, len(rows))
		for _, r := range rows {
			value, ok := r["label"].(string)
			if !ok {
				t.Fatalf("unexpected SQLite row: %#v", r)
			}
			values = append(values, value)
		}
		return values
	}
	for _, d := range []*db.DB{a, b} {
		if _, err := d.ExecuteContext(t.Context(), "CREATE TABLE records (label TEXT NOT NULL)"); err != nil {
			t.Fatal(err)
		}
	}
	add(a, "A")
	add(b, "B")
	if !slices.Equal(labels(a), []string{"A"}) || !slices.Equal(labels(b), []string{"B"}) {
		t.Fatal("application writes crossed the connection boundary")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.QueryContext(t.Context(), "SELECT label FROM records"); !errors.Is(err, db.ErrDatabaseClosed) {
		t.Fatalf("closed app still accepted a query: %v", err)
	}
	add(b, "C")
	if !slices.Equal(labels(b), []string{"B", "C"}) {
		t.Fatal("closing app A disrupted application B")
	}
}
