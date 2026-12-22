package tests

import (
	"strings"
	"testing"

	"minidb/internal/engine"
	"minidb/internal/sql"
)

type execer interface {
	Exec(string) ([]*sql.Result, error)
}

func open(t testing.TB, fsys *memFS, ckpt int64) *engine.DB {
	t.Helper()
	db, err := engine.Open("db", engine.Options{FS: fsys, CachePages: 32, CheckpointBytes: ckpt})
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func exec(t testing.TB, e execer, q string) *sql.Result {
	t.Helper()
	rs, err := e.Exec(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	if len(rs) == 0 {
		return nil
	}
	return rs[len(rs)-1]
}

func rowStrings(r *sql.Result) []string {
	out := []string{}
	for _, row := range r.Rows {
		parts := make([]string, len(row))
		for i, v := range row {
			parts[i] = v.String()
		}
		out = append(out, strings.Join(parts, "|"))
	}
	return out
}

func expect(t testing.TB, e execer, q string, want ...string) {
	t.Helper()
	got := rowStrings(exec(t, e, q))
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s\n  obtido:   %q\n  esperado: %q", q, got, want)
	}
}

func verify(t testing.TB, db *engine.DB) {
	t.Helper()
	if _, err := db.Verify(); err != nil {
		t.Fatal(err)
	}
}
