package env

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/dotenvtest"
)

func TestLegacyDatabaseFieldCompatibility(t *testing.T) {
	// The compatibility surface is the historical single [DATABASE] store,
	// not every option added to modern named connection configurations.
	const oldPrefix = "DATABASE_"
	const newPrefix = "DATABASE_CONNECTIONS_MYSQL_"
	const modernOnly = "MAX_OPEN_CONNS_LIMIT"
	fields := []string{
		"TYPE", "HOSTNAME", "HOSTPORT", "USERNAME", "PASSWORD", "DATABASE",
		"CHARSET", "PREFIX", "DEBUG", "AUTO_TIMESTAMP", "CREATE_TIME_FIELD",
		"UPDATE_TIME_FIELD", "TIMESTAMP_VALUE_TYPE", "MAX_OPEN_CONNS", "MAX_IDLE_CONNS",
		"CONN_MAX_LIFETIME_SECONDS", "CONN_MAX_IDLE_TIME_SECONDS", "PARAMS",
	}

	lines := []string{"[DATABASE]", modernOnly + "=synthetic-only"}
	for _, field := range fields {
		lines = append(lines, field+"=file-"+field)
	}
	file := filepath.Join(t.TempDir(), ".env")
	if err := dotenvtest.WriteFile(file, []byte(strings.Join(lines, "\n"))); err != nil {
		t.Fatal(err)
	}
	manager := NewEnv()
	if err := manager.Load(file); err != nil {
		t.Fatal(err)
	}

	// FileValues is an independent snapshot; neither test input nor lookup
	// depends on the machine's process environment.
	fileValues := manager.FileValues()
	for _, field := range fields {
		legacy, canonical := oldPrefix+field, newPrefix+field
		if fileValues[legacy] != "file-"+field || fileValues[canonical] != "file-"+field {
			t.Errorf("file field %s or canonical alias %s not populated", legacy, canonical)
		}
	}
	if got := fileValues[oldPrefix+modernOnly]; got != "synthetic-only" {
		t.Errorf("original modern-only file key not preserved, got %q", got)
	}
	if _, ok := fileValues[newPrefix+modernOnly]; ok {
		t.Error("modern-only old spelling unexpectedly gained a file alias")
	}

	for _, tc := range []struct {
		name      string
		canonical *string
		legacy    bool
		want      func(string) string
	}{
		{"file", nil, false, func(f string) string { return "file-" + f }},
		{"legacy process", nil, true, func(f string) string { return "legacy-" + f }},
		{"canonical process", new("canonical"), true, func(string) string { return "canonical" }},
		{"empty canonical process", new(""), true, func(string) string { return "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			process := map[string]string{oldPrefix + modernOnly: "synthetic-process-only"}
			for _, field := range fields {
				if tc.legacy {
					process[oldPrefix+field] = "legacy-" + field
				}
				if tc.canonical != nil {
					process[newPrefix+field] = *tc.canonical
				}
			}
			frozen := &Env{data: fileValues, processSnapshot: process}
			all := frozen.All()
			read := []struct {
				name   string
				lookup func(string) (string, bool)
			}{
				{"live lookup", func(key string) (string, bool) {
					return manager.lookup(key, func(key string) (string, bool) {
						value, ok := process[key]
						return value, ok
					})
				}},
				{"frozen lookup", frozen.Lookup},
				{"frozen All", func(key string) (string, bool) {
					value, ok := all[key]
					return value, ok
				}},
			}
			for _, view := range read {
				for _, field := range fields {
					key, want := newPrefix+field, tc.want(field)
					if got, ok := view.lookup(key); !ok || got != want {
						t.Errorf("%s %s: got %q, %v; want %q, true", view.name, key, got, ok, want)
					}
				}
				if got, ok := view.lookup(newPrefix + modernOnly); ok {
					t.Errorf("%s unexpectedly mapped modern-only old spelling to %q", view.name, got)
				}
			}
		})
	}
}
