package main

import (
	"path/filepath"
	"strings"
	"testing"

	"minidb/internal/engine"
)

func runREPL(t *testing.T, interactive bool, input string) (string, error) {
	t.Helper()
	db, err := engine.Open(filepath.Join(t.TempDir(), "r.db"), engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var out strings.Builder
	err = newREPL(db, &out, interactive).run(strings.NewReader(input))
	return out.String(), err
}

func TestREPLCommands(t *testing.T) {
	out, err := runREPL(t, true, `CREATE TABLE t (id INT PRIMARY KEY,
  nome TEXT);
CREATE INDEX inome ON t (nome);
INSERT INTO t VALUES (1, 'ponto; e vírgula'), (2, 'a'),
  (3, NULL);
.tables
.schema t
.explain SELECT * FROM t WHERE nome = 'a'
SELECT * FROM t WHERE id = 1;
SELECT erro;
.nada
.checkpoint
.vacuum
.verify
.stats
SELECT id FROM t WHERE nome IS NULL`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"   ...> ", "3 linhas inseridas", "\nminidb> t\n", "CREATE INDEX inome ON t (nome);", "IndexScan using inome on t (nome = 'a')",
		"1  | ponto; e vírgula", "erro: erro de sintaxe", "comando desconhecido .nada", "checkpoint concluído",
		"versões removidas", "íntegro: ", "páginas: ", "id\n--\n3\n(1 linha)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("falta %q na saída:\n%s", want, out)
		}
	}
}

func TestScriptStopsAtFirstError(t *testing.T) {
	out, err := runREPL(t, false, "CREATE TABLE t (id INT PRIMARY KEY);\nINSERT INTO x VALUES (1);\nINSERT INTO t VALUES (1);\n")
	if err == nil || strings.Contains(out, "inserida") {
		t.Fatalf("err=%v, saída:\n%s", err, out)
	}
}

func TestControlCharactersAreNotPrintedRaw(t *testing.T) {
	out, err := runREPL(t, false, "CREATE TABLE t (id TEXT PRIMARY KEY); INSERT INTO t VALUES ('\x1b[2J'); SELECT * FROM t;")
	if err != nil || strings.Contains(out, "\x1b") {
		t.Fatalf("err=%v, saída %q", err, out)
	}
}
