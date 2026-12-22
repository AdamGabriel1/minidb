package tests

import (
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"minidb/internal/btree"
	"minidb/internal/engine"
	"minidb/internal/sql"
)

func people(t testing.TB) *engine.DB {
	db := open(t, newMemFS(), noCkpt)
	exec(t, db, `
		CREATE TABLE p (id INT PRIMARY KEY, nome TEXT, altura FLOAT, ativo BOOL); -- comentário
		CREATE INDEX inome ON p (nome);
		CREATE INDEX ialtura ON p (altura);
		INSERT INTO p VALUES
			(1, 'Ana', 1.6, TRUE), (2, 'Bruno', 1.8, FALSE), (3, 'Carla', NULL, TRUE),
			(4, NULL, 1.7, NULL), (5, 'D''Ávila', 2, TRUE)`)
	return db
}

func TestSelect(t *testing.T) {
	db := people(t)
	for _, c := range []struct {
		q    string
		want []string
	}{
		{"SELECT * FROM p WHERE id = 5", []string{"5|D'Ávila|2|TRUE"}},
		{"select NOME, id from P where ID <= 2", []string{"Ana|1", "Bruno|2"}},
		{"SELECT id FROM p WHERE id != 1 AND id <> 2", []string{"3", "4", "5"}},
		{"SELECT id FROM p WHERE id > 1 AND id < 4", []string{"2", "3"}},
		{"SELECT id FROM p WHERE 4 <= id", []string{"4", "5"}},
		{"SELECT id FROM p WHERE id > 5 AND id < 2", nil},
		{"SELECT id FROM p WHERE id = 1 AND id = 2", nil},
		{"SELECT id FROM p WHERE nome = 'Ana' OR altura >= 1.8", []string{"1", "2", "5"}},
		{"SELECT id FROM p WHERE (nome = 'Ana' OR nome = 'Bruno') AND ativo = FALSE", []string{"2"}},
		{"SELECT id FROM p WHERE nome = 'Ana' OR nome = 'Bruno' AND ativo = FALSE", []string{"1", "2"}},
		{"SELECT id FROM p WHERE altura IS NULL", []string{"3"}},
		{"SELECT id FROM p WHERE nome IS NOT NULL AND altura IS NOT NULL", []string{"1", "2", "5"}},
		{"SELECT id FROM p WHERE ativo", []string{"1", "3", "5"}},
		// NULL é desconhecido: não satisfaz nem a condição nem o contrário dela.
		{"SELECT id FROM p WHERE altura = NULL", nil},
		{"SELECT id FROM p WHERE altura < 1.65 OR altura >= 1.65", []string{"1", "2", "4", "5"}},
		{"SELECT id FROM p WHERE altura != 1.6", []string{"2", "4", "5"}},
		// INT e FLOAT se comparam pelo valor.
		{"SELECT id FROM p WHERE altura = 2", []string{"5"}},
		{"SELECT id FROM p WHERE id > 3.5", []string{"4", "5"}},
		{"SELECT id FROM p WHERE id = 3.0", []string{"3"}},
		{"SELECT id FROM p ORDER BY altura", []string{"3", "1", "4", "2", "5"}},
		{"SELECT id FROM p ORDER BY altura DESC LIMIT 2", []string{"5", "2"}},
		{"SELECT id FROM p ORDER BY ativo DESC, id DESC", []string{"5", "3", "1", "2", "4"}},
		{"SELECT id FROM p LIMIT 0", nil},
		{"SELECT id FROM p WHERE nome > 'B' LIMIT 1", []string{"2"}},
	} {
		expect(t, db, c.q, c.want...)
	}
}

func TestUpdateAndDelete(t *testing.T) {
	db := people(t)
	if r := exec(t, db, "UPDATE p SET altura = 1.5, ativo = NULL WHERE nome = 'Ana'"); r.Affected != 1 {
		t.Fatalf("%+v", r)
	}
	expect(t, db, "SELECT * FROM p WHERE altura < 1.55", "1|Ana|1.5|NULL")
	expect(t, db, "SELECT id FROM p WHERE altura = 1.6")

	exec(t, db, "UPDATE p SET altura = id WHERE id >= 4") // coluna INT em coluna FLOAT
	expect(t, db, "SELECT id, altura FROM p WHERE altura > 3", "4|4", "5|5")

	exec(t, db, "UPDATE p SET id = 50 WHERE id = 5")
	expect(t, db, "SELECT id FROM p WHERE nome = 'D''Ávila'", "50")

	if r := exec(t, db, "DELETE FROM p WHERE altura >= 4"); r.Affected != 2 {
		t.Fatalf("%+v", r)
	}
	expect(t, db, "SELECT id FROM p", "1", "2", "3")
	verify(t, db)
	if r := exec(t, db, "DELETE FROM p"); r.Affected != 3 {
		t.Fatalf("%+v", r)
	}
	expect(t, db, "SELECT * FROM p")
	exec(t, db, "INSERT INTO p (nome, id) VALUES ('volta', 1)")
	expect(t, db, "SELECT * FROM p", "1|volta|NULL|NULL")
	verify(t, db)
}

func TestUpdatePermutesPrimaryKeys(t *testing.T) {
	db := open(t, newMemFS(), noCkpt)
	exec(t, db, `CREATE TABLE t (a INT PRIMARY KEY, b INT); CREATE INDEX ib ON t (b);
		INSERT INTO t VALUES (1, 2), (2, 3), (3, 1); UPDATE t SET a = b, b = a`)
	expect(t, db, "SELECT * FROM t", "1|3", "2|1", "3|2")
	verify(t, db)
}

func TestExplain(t *testing.T) {
	db := people(t)
	for _, c := range []struct {
		q    string
		want []string
	}{
		{"SELECT * FROM p", []string{"SeqScan on p"}},
		{"SELECT * FROM p WHERE ativo = TRUE", []string{"Filter (ativo = TRUE)", "-> SeqScan on p"}},
		{"SELECT * FROM p WHERE nome = 'Ana'", []string{"Filter (nome = 'Ana')", "-> IndexScan using inome on p (nome = 'Ana')"}},
		{"SELECT * FROM p WHERE id = 1 AND nome = 'Ana'", []string{"Filter (id = 1 AND nome = 'Ana')", "-> IndexScan using PRIMARY KEY on p (id = 1)"}},
		{"SELECT * FROM p WHERE altura >= 1 AND altura < 2 ORDER BY altura LIMIT 3", []string{"Limit (3)",
			"-> Filter (altura >= 1 AND altura < 2)", "  -> IndexScan using ialtura on p (altura >= 1 AND altura < 2)"}},
		{"SELECT * FROM p WHERE altura IS NULL", []string{"Filter (altura IS NULL)", "-> IndexScan using ialtura on p (altura IS NULL)"}},
		// OR e != não limitam o intervalo a percorrer.
		{"SELECT * FROM p WHERE nome = 'Ana' OR id = 2", []string{"Filter (nome = 'Ana' OR id = 2)", "-> SeqScan on p"}},
		{"SELECT * FROM p WHERE nome != 'Ana'", []string{"Filter (nome != 'Ana')", "-> SeqScan on p"}},
		{"SELECT * FROM p ORDER BY id", []string{"SeqScan on p"}},
		{"SELECT * FROM p ORDER BY nome DESC", []string{"Sort (nome DESC)", "-> SeqScan on p"}},
		{"DELETE FROM p WHERE id = 1", []string{"Delete from p", "-> Filter (id = 1)", "  -> IndexScan using PRIMARY KEY on p (id = 1)"}},
		{"UPDATE p SET nome = 'x'", []string{"Update p", "-> SeqScan on p"}},
		{"INSERT INTO p (id) VALUES (9), (10)", []string{"Insert into p (2)"}},
	} {
		expect(t, db, "EXPLAIN "+c.q, c.want...)
	}
	expect(t, db, "SELECT id FROM p", "1", "2", "3", "4", "5") // EXPLAIN nada executa
}

func TestTransactionsInSQL(t *testing.T) {
	db := people(t)
	s := db.Session()
	exec(t, s, "BEGIN; DELETE FROM p; ROLLBACK")
	expect(t, s, "SELECT id FROM p WHERE id < 3", "1", "2")

	exec(t, s, "BEGIN; CREATE TABLE q (id INT PRIMARY KEY); INSERT INTO q VALUES (1); CREATE INDEX iq ON q (id)")
	expect(t, s, "SELECT * FROM q", "1")
	if _, err := db.Exec("SELECT * FROM q"); !errors.Is(err, sql.ErrSemantic) {
		t.Fatalf("DDL não confirmado visível para outros: %v", err)
	}
	exec(t, s, "ROLLBACK")
	if _, err := s.Exec("SELECT * FROM q"); !errors.Is(err, sql.ErrSemantic) {
		t.Fatalf("DDL sobreviveu ao ROLLBACK: %v", err)
	}

	// Um comando que falha na metade não deixa rastro.
	if _, err := s.Exec("INSERT INTO p (id) VALUES (100), (1)"); !errors.Is(err, sql.ErrDuplicateKey) {
		t.Fatal(err)
	}
	expect(t, s, "SELECT id FROM p WHERE id = 100")

	// Erro de execução aborta a transação; erro semântico não.
	exec(t, s, "BEGIN; INSERT INTO p (id) VALUES (200)")
	if _, err := s.Exec("SELECT nada FROM p"); !errors.Is(err, sql.ErrSemantic) {
		t.Fatal(err)
	}
	expect(t, s, "SELECT id FROM p WHERE id = 200", "200")
	if _, err := s.Exec("INSERT INTO p (id) VALUES (200)"); !errors.Is(err, sql.ErrDuplicateKey) {
		t.Fatal(err)
	}
	if _, err := s.Exec("INSERT INTO p (id) VALUES (201)"); !errors.Is(err, engine.ErrTxAborted) {
		t.Fatal(err)
	}
	exec(t, s, "ROLLBACK")
	expect(t, s, "SELECT id FROM p WHERE id >= 100")

	for q, want := range map[string]error{"COMMIT": engine.ErrNoTx, "ROLLBACK": engine.ErrNoTx, "BEGIN; BEGIN": engine.ErrInTx} {
		if _, err := db.Exec(q); !errors.Is(err, want) {
			t.Errorf("%s: %v", q, err)
		}
	}
}

func TestErrors(t *testing.T) {
	db := people(t)
	long := strings.Repeat("k", 1000)
	for want, queries := range map[error][]string{
		sql.ErrSyntax: {
			"SELEC * FROM p", "SELECT FROM p", "SELECT * FROM p WHERE", "SELECT * FROM p LIMIT -1", "SELECT * FROM p LIMIT 1.5",
			"INSERT INTO p VALUES (1", "INSERT INTO p VALUES ('aberto)", "SELECT * FROM p SELECT * FROM p", "SELECT 1a FROM p",
			"CREATE TABLE t (id BLOB PRIMARY KEY)", "SELECT * FROM p WHERE id = 99999999999999999999",
			"INSERT INTO p VALUES (1e999)", "EXPLAIN CREATE TABLE x (id INT PRIMARY KEY)", "SELECT @ FROM p",
			"SELECT * FROM p WHERE " + strings.Repeat("(", 100000) + "id",
		},
		sql.ErrSemantic: {
			"SELECT * FROM nada", "SELECT nada FROM p", "SELECT * FROM p WHERE nome = 1", "SELECT * FROM p WHERE id",
			"SELECT * FROM p WHERE nome AND ativo", "SELECT * FROM p ORDER BY nada", "INSERT INTO p VALUES (1)",
			"INSERT INTO p (id, id) VALUES (1, 2)", "INSERT INTO p (id) VALUES (1.5)", "INSERT INTO p (nome) VALUES ('sem pk')",
			"UPDATE p SET id = NULL", "UPDATE p SET nome = 5", "UPDATE p SET nome = 'a', nome = 'b'",
			"CREATE TABLE p (id INT PRIMARY KEY)", "CREATE TABLE q (a INT, a INT PRIMARY KEY)", "CREATE TABLE q (a INT)",
			"CREATE TABLE q (a INT PRIMARY KEY, b INT PRIMARY KEY)", "CREATE INDEX inome ON p (id)", "CREATE INDEX x ON p (nada)",
			"CREATE INDEX x ON nada (id)", "EXPLAIN SELECT * FROM nada",
		},
		sql.ErrDuplicateKey:  {"INSERT INTO p (id) VALUES (1)", "UPDATE p SET id = 1 WHERE id = 2", "UPDATE p SET id = 7"},
		btree.ErrKeyTooLarge: {"INSERT INTO p (id, nome) VALUES (9, '" + long + "')"},
	} {
		for _, q := range queries {
			if _, err := db.Exec(q); !errors.Is(err, want) {
				t.Errorf("%.80s\n  esperado %v, veio %v", q, want, err)
			}
		}
	}
	expect(t, db, "SELECT id FROM p", "1", "2", "3", "4", "5")
	verify(t, db)
}

func TestExtremeValuesRoundTrip(t *testing.T) {
	fsys := newMemFS()
	db := open(t, fsys, noCkpt)
	exec(t, db, "CREATE TABLE i (k INT PRIMARY KEY); CREATE TABLE f (k FLOAT PRIMARY KEY); CREATE TABLE s (k TEXT PRIMARY KEY, v TEXT)")
	exec(t, db, "INSERT INTO i VALUES (9223372036854775807), (0), (-1), (-9223372036854775808)")
	expect(t, db, "SELECT * FROM i", "-9223372036854775808", "-1", "0", "9223372036854775807")
	// 2^63 não cabe em INT, mas a comparação com ele ainda é exata.
	expect(t, db, "SELECT * FROM i WHERE k >= 9223372036854775807.0")
	expect(t, db, "SELECT * FROM i WHERE k < 9223372036854775807.0 AND k > 0", "9223372036854775807")
	exec(t, db, "INSERT INTO f VALUES (1e300), (-0.0), (-1e-300), (3), (-2.5)")
	expect(t, db, "SELECT * FROM f", "-2.5", "-1e-300", "-0", "3", "1e+300")
	expect(t, db, "SELECT k FROM f WHERE k = 0", "-0")
	if _, err := db.Exec("INSERT INTO f VALUES (0.0)"); !errors.Is(err, sql.ErrDuplicateKey) {
		t.Fatalf("0.0 e -0.0 são a mesma chave: %v", err)
	}
	big := strings.Repeat("ação\x00", 40000)
	exec(t, db, "INSERT INTO s VALUES ('', 'vazio'), ('a\x00b', '"+big+"'), ('a', 'x'), ('a\x00', 'y')")
	db2 := open(t, fsys.kill(), noCkpt)
	expect(t, db2, "SELECT k FROM s", "", "a", "a\x00", "a\x00b")
	expect(t, db2, "SELECT v FROM s WHERE k = 'a\x00b'", big)
	verify(t, db2)
}

// Propriedade: o plano escolhido nunca muda o resultado. A mesma consulta roda
// em uma tabela com índices e em outra sem nenhum e com outra chave primária.
func TestIndexesNeverChangeResults(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	db := open(t, newMemFS(), noCkpt)
	exec(t, db, `CREATE TABLE a (id INT PRIMARY KEY, i INT, f FLOAT, s TEXT, b BOOL);
		CREATE INDEX ai ON a (i); CREATE INDEX af ON a (f); CREATE INDEX as1 ON a (s); CREATE INDEX ab ON a (b);
		CREATE TABLE n (z INT PRIMARY KEY, id INT, i INT, f FLOAT, s TEXT, b BOOL)`)
	lit := func(col string) string {
		if r.Intn(8) == 0 {
			return "NULL"
		}
		switch col {
		case "id", "i":
			return fmt.Sprint(r.Intn(20) - 5)
		case "f":
			return fmt.Sprintf("%.1f", float64(r.Intn(40)-10)/4)
		case "s":
			return "'" + strings.Repeat(string(rune('a'+r.Intn(3))), r.Intn(3)) + "'"
		}
		return []string{"TRUE", "FALSE"}[r.Intn(2)]
	}
	cols := []string{"id", "i", "f", "s", "b"}
	var where func(depth int) string
	where = func(depth int) string {
		if depth > 0 && r.Intn(3) > 0 {
			return "(" + where(depth-1) + []string{" AND ", " AND ", " OR "}[r.Intn(3)] + where(depth-1) + ")"
		}
		c := cols[r.Intn(len(cols))]
		if r.Intn(6) == 0 {
			return c + []string{" IS NULL", " IS NOT NULL"}[r.Intn(2)]
		}
		src := c
		if c == "i" && r.Intn(2) == 0 {
			src = "f" // compara INT com literal FLOAT
		}
		op := []string{"=", "!=", "<", "<=", ">", ">="}[r.Intn(6)]
		if r.Intn(4) == 0 {
			return lit(src) + " " + op + " " + c
		}
		return c + " " + op + " " + lit(src)
	}
	indexScans := 0
	for step := 0; step < 2000; step++ {
		if step%200 == 199 {
			if _, err := db.Vacuum(); err != nil {
				t.Fatal(err)
			}
			verify(t, db)
		}
		switch r.Intn(6) {
		case 0:
			row := fmt.Sprintf("%d, %s, %s, %s, %s", step, lit("i"), lit("f"), lit("s"), lit("b"))
			exec(t, db, fmt.Sprintf("INSERT INTO a VALUES (%s); INSERT INTO n VALUES (%d, %s)", row, -step, row))
		case 1:
			c := cols[1+r.Intn(4)]
			set, w := c+" = "+lit(c), where(2)
			x := exec(t, db, "UPDATE a SET "+set+" WHERE "+w)
			y := exec(t, db, "UPDATE n SET "+set+" WHERE "+w)
			if x.Affected != y.Affected {
				t.Fatalf("UPDATE %s WHERE %s: %d × %d", set, w, x.Affected, y.Affected)
			}
		case 2:
			if r.Intn(4) == 0 {
				w := where(3) + " AND i = " + lit("i")
				exec(t, db, "DELETE FROM a WHERE "+w)
				exec(t, db, "DELETE FROM n WHERE "+w)
			}
		default:
			w := where(3)
			q := "SELECT id, i, f, s, b FROM %s WHERE " + w
			c := cols[r.Intn(len(cols))]
			dir := []string{"", " DESC"}[r.Intn(2)]
			x := rowStrings(exec(t, db, fmt.Sprintf(q, "a")))
			y := rowStrings(exec(t, db, fmt.Sprintf(q, "n")))
			sort.Strings(x)
			sort.Strings(y)
			if strings.Join(x, "\n") != strings.Join(y, "\n") {
				t.Fatalf("WHERE %s: %d × %d linhas", w, len(x), len(y))
			}
			tail := " ORDER BY " + c + dir + ", id LIMIT " + fmt.Sprint(r.Intn(10))
			expect(t, db, fmt.Sprintf(q, "a")+tail, rowStrings(exec(t, db, fmt.Sprintf(q, "n")+tail))...)
			for _, l := range rowStrings(exec(t, db, "EXPLAIN "+fmt.Sprintf(q, "a"))) {
				if strings.Contains(l, "IndexScan") {
					indexScans++
				}
			}
		}
	}
	if indexScans < 200 {
		t.Fatalf("só %d consultas usaram índice; o teste perdeu o sentido", indexScans)
	}
	verify(t, db)
}

// Qualquer entrada resulta em comandos ou em ErrSyntax, nunca em pânico. E a
// forma impressa de um WHERE volta a ser analisada com o mesmo significado.
func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"SELECT a, b FROM t WHERE (a = 1 OR b IS NOT NULL) AND c >= -2.5e3 ORDER BY a DESC, b LIMIT 3;",
		"CREATE TABLE t (id INT PRIMARY KEY, x TEXT); CREATE INDEX i ON t (x)",
		"INSERT INTO t (a) VALUES ('it''s'), (NULL), (TRUE)", "UPDATE t SET a = b, c = 'x' WHERE a = (b = c)",
		"EXPLAIN DELETE FROM t -- fim", "BEGIN; COMMIT; ROLLBACK", "'", "\xff", "SELECT * FROM t WHERE ((a))",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, src string) {
		sql.Complete(src)
		stmts, err := sql.Parse(src)
		if err != nil {
			if !errors.Is(err, sql.ErrSyntax) {
				t.Fatalf("erro sem tipo: %v", err)
			}
			return
		}
		for _, s := range stmts {
			q, ok := s.(*sql.Select)
			if !ok || q.Where == nil {
				continue
			}
			text := q.Where.String()
			again, err := sql.Parse("SELECT * FROM t WHERE " + text)
			if err != nil {
				t.Fatalf("%q não volta a ser analisado: %v", text, err)
			}
			if got := again[0].(*sql.Select).Where.String(); got != text {
				t.Fatalf("%q virou %q", text, got)
			}
		}
	})
}
