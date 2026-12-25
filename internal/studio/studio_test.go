package studio

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func call(t *testing.T, s *Studio, name string, req request) object {
	t.Helper()
	body, _ := json.Marshal(req)
	var out object
	if err := json.Unmarshal(s.Call(name, body), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func ok(t *testing.T, s *Studio, sess, sql string) object {
	t.Helper()
	out := call(t, s, "exec", request{Sessao: sess, SQL: sql})
	if out["erro"] != nil {
		t.Fatalf("%s: %v", sql, out["erro"])
	}
	return out
}

func newStudio(t *testing.T) *Studio {
	t.Helper()
	s, err := NewMemory()
	if err != nil {
		t.Fatal(err)
	}
	ok(t, s, "A", "CREATE TABLE t (id INT PRIMARY KEY, nome TEXT); CREATE INDEX i ON t (nome)")
	return s
}

func space(t *testing.T, st object, name string) uint32 {
	t.Helper()
	for _, e := range st["espacos"].([]any) {
		if e := e.(object); e["nome"] == name {
			return uint32(e["id"].(float64))
		}
	}
	t.Fatalf("espaço %s ausente", name)
	return 0
}

func TestTreeShowsReadableKeys(t *testing.T) {
	s := newStudio(t)
	var rows []string
	for i := -200; i < 200; i++ { // negativos exercitam a codificação que preserva a ordem
		rows = append(rows, fmt.Sprintf("(%d, 'nome %03d %s')", i, i+200, strings.Repeat("x", 40)))
	}
	ok(t, s, "A", "INSERT INTO t VALUES "+strings.Join(rows, ","))
	st := call(t, s, "estado", request{})
	st = call(t, s, "estado", request{Espaco: space(t, st, "t")})
	nodes := st["nos"].([]any)
	root := nodes[0].(object)
	if root["folha"].(bool) || len(root["filhos"].([]any)) != len(root["chaves"].([]any))+1 {
		t.Fatalf("raiz inesperada: %v", root)
	}
	want := -200
	leaves := map[float64]string{}
	for _, n := range nodes {
		n := n.(object)
		if !n["folha"].(bool) {
			continue
		}
		keys := n["chaves"].([]any)
		leaves[n["pagina"].(float64)] = keys[0].(object)["chave"].(string)
		for _, k := range keys {
			if got := k.(object)["chave"]; got != fmt.Sprint(want) {
				t.Fatalf("chave %v, esperada %d", got, want)
			}
			want++
		}
	}
	if want != 200 {
		t.Fatalf("última chave %d", want)
	}
	// Cada separador é a primeira chave do filho à sua direita.
	for i, k := range root["chaves"].([]any) {
		child := root["filhos"].([]any)[i+1].(float64)
		if got := k.(object)["chave"]; got != leaves[child] {
			t.Fatalf("separador %v, folha começa em %s", got, leaves[child])
		}
	}
}

func TestSnapshotsAndVersions(t *testing.T) {
	s := newStudio(t)
	ok(t, s, "A", "INSERT INTO t VALUES (1, 'antes')")
	ok(t, s, "B", "BEGIN")
	ok(t, s, "A", "UPDATE t SET nome = 'depois' WHERE id = 1")
	if got := fmt.Sprint(ok(t, s, "B", "SELECT nome FROM t")); !strings.Contains(got, "antes") {
		t.Fatalf("B deveria ver o valor antigo: %s", got)
	}
	st := call(t, s, "estado", request{})
	vs := st["versoes"].([]any)
	if len(vs) != 2 || vs[0].(object)["linha"] != "id=1, nome=depois" || vs[1].(object)["linha"] != "id=1, nome=antes" {
		t.Fatalf("versões: %v", vs)
	}
	if b := st["sessoes"].(object)["B"].(object); b["aberta"] != true {
		t.Fatalf("sessão B: %v", b)
	}
	ok(t, s, "B", "COMMIT")
	call(t, s, "vacuum", request{})
	if vs := call(t, s, "estado", request{})["versoes"].([]any); len(vs) != 1 {
		t.Fatalf("após o vacuum: %v", vs)
	}
}

func TestKillKeepsOnlyCommitted(t *testing.T) {
	s := newStudio(t)
	ok(t, s, "A", "INSERT INTO t VALUES (1, 'fica')")
	ok(t, s, "B", "BEGIN; INSERT INTO t VALUES (2, 'some')")
	msg := call(t, s, "matar", request{})
	if !strings.Contains(fmt.Sprint(msg["mensagem"]), "1 sem COMMIT descartadas") {
		t.Fatalf("mensagem: %v", msg)
	}
	got := fmt.Sprint(ok(t, s, "A", "SELECT * FROM t"))
	if !strings.Contains(got, "fica") || strings.Contains(got, "some") {
		t.Fatalf("após matar: %s", got)
	}
	if v := call(t, s, "verificar", request{}); v["erro"] != nil {
		t.Fatal(v["erro"])
	}
}

func TestUncommittedTableInWAL(t *testing.T) {
	s := newStudio(t)
	ok(t, s, "A", "BEGIN; CREATE TABLE nova (id INT PRIMARY KEY); INSERT INTO nova VALUES (1)")
	if st := call(t, s, "estado", request{}); st["erro"] != nil || len(st["wal"].([]any)) == 0 {
		t.Fatalf("estado: %v", st["erro"])
	}
}

func TestBadCallsReturnErrors(t *testing.T) {
	s := newStudio(t)
	for name, body := range map[string]string{"nada": "{}", "exec": `{"sessao":"C"}`, "estado": "{"} {
		if got := string(s.Call(name, []byte(body))); !strings.Contains(got, `"erro"`) {
			t.Errorf("%s: %s", name, got)
		}
	}
}
