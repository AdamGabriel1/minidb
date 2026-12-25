package tests

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"math/rand"
	osexec "os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"minidb/internal/engine"
	"minidb/internal/sql"
)

var (
	sqliteSeed = flag.Int64("sqlite.seed", 0, "repete só esta semente em TestAgainstSQLite")
	sqliteRuns = flag.Int("sqlite.runs", 150, "quantas sementes TestAgainstSQLite usa")
)

type fuzzCol struct {
	name string
	typ  sql.Type
}

// sqlGen gera comandos válidos para o minidb e com o mesmo sentido no SQLite.
type sqlGen struct {
	*rand.Rand
	table string
	cols  []fuzzCol // a primeira é a chave primária
}

var fuzzTypes = []sql.Type{sql.TypeInt, sql.TypeText, sql.TypeFloat, sql.TypeBool}

func (g *sqlGen) pick(s ...string) string { return s[g.Intn(len(s))] }

func (g *sqlGen) literal(t sql.Type) string {
	switch t {
	case sql.TypeInt:
		if g.Intn(4) == 0 {
			return g.pick("9223372036854775807", "-9223372036854775808", "9007199254740993", "9007199254740992", "-1", "0", "256", "-256")
		}
		return strconv.Itoa(g.Intn(24) - 6)
	case sql.TypeText:
		return g.pick("''", "'a'", "'A'", "'ab'", "'b'", "'é'", "'z'", "'it''s'", "'10'", "'9'", "'日本'", "'a b'", "'"+strings.Repeat("x", 300)+"'")
	case sql.TypeFloat:
		if g.Intn(3) == 0 {
			return g.literal(sql.TypeInt)
		}
		return g.pick("0.5", "-0.5", "1.0", "2.5", "-0.0", "1e300", "-1e300", "1e-300", "9007199254740993.0", "9223372036854775808.0", "0.1", "3.0")
	}
	return g.pick("TRUE", "FALSE")
}

func (g *sqlGen) nullable(t sql.Type) string {
	if g.Intn(6) == 0 {
		return "NULL"
	}
	return g.literal(t)
}

func numericType(t sql.Type) bool { return t == sql.TypeInt || t == sql.TypeFloat }

func (g *sqlGen) operand(t sql.Type) string {
	if g.Intn(4) == 0 {
		for _, i := range g.Perm(len(g.cols)) {
			if c := g.cols[i]; c.typ == t || numericType(c.typ) && numericType(t) {
				return c.name
			}
		}
	}
	if numericType(t) {
		t = fuzzTypes[g.Intn(2)*2]
	}
	return g.nullable(t)
}

func (g *sqlGen) cond(depth int) string {
	if depth > 0 && g.Intn(2) == 0 {
		op, terms := g.pick(" AND ", " OR "), []string{}
		for range 2 + g.Intn(2) {
			terms = append(terms, "("+g.cond(depth-1)+")")
		}
		return strings.Join(terms, op)
	}
	c := g.cols[g.Intn(len(g.cols))]
	switch g.Intn(12) {
	case 0:
		return c.name + g.pick(" IS NULL", " IS NOT NULL")
	case 1:
		if depth > 0 {
			return "(" + g.cond(depth-1) + ")" + g.pick(" = ", " != ", " IS NULL OR ") + g.pick("TRUE", "FALSE")
		}
	}
	l, r := c.name, g.operand(c.typ)
	if g.Intn(4) == 0 {
		l, r = r, l
	}
	return l + g.pick(" = ", " != ", " <> ", " < ", " <= ", " > ", " >= ") + r
}

func (g *sqlGen) where() string {
	if g.Intn(5) == 0 {
		return ""
	}
	return " WHERE " + g.cond(2)
}

func (g *sqlGen) selectStmt() string {
	order := []string{}
	for _, i := range g.Perm(len(g.cols))[:g.Intn(3)] {
		order = append(order, g.cols[i].name+g.pick("", " ASC", " DESC"))
	}
	// A chave no fim desempata, para a ordem ser única nos dois bancos.
	s := "SELECT * FROM " + g.table + g.where() + " ORDER BY " + strings.Join(append(order, g.cols[0].name+g.pick("", " DESC")), ", ")
	// Uma coluna repetida no ORDER BY é inofensiva nos dois.
	if g.Intn(3) == 0 {
		s += fmt.Sprintf(" LIMIT %d", g.Intn(8))
	}
	return s
}

func (g *sqlGen) write() string {
	switch g.Intn(6) {
	case 0:
		return "DELETE FROM " + g.table + " WHERE " + g.cond(2)
	case 1, 2:
		sets := []string{}
		for _, i := range g.Perm(len(g.cols))[:1+g.Intn(2)] {
			c := g.cols[i]
			v := g.nullable(c.typ)
			switch {
			case i == 0:
				// Só literal: copiar outra coluna pode colidir no meio do comando,
				// e a ordem das linhas não é a mesma nos dois bancos.
				v = g.literal(c.typ)
			case c.typ == sql.TypeBool && g.Intn(2) == 0:
				v = "(" + g.cond(1) + ")"
			case g.Intn(3) == 0:
				for _, j := range g.Perm(len(g.cols)) {
					if g.cols[j].typ == c.typ {
						v = g.cols[j].name
						break
					}
				}
			}
			sets = append(sets, c.name+" = "+v)
		}
		return "UPDATE " + g.table + " SET " + strings.Join(sets, ", ") + g.where()
	}
	rows := []string{}
	for range 1 + g.Intn(4) {
		vals := []string{g.literal(g.cols[0].typ)}
		for _, c := range g.cols[1:] {
			vals = append(vals, g.nullable(c.typ))
		}
		rows = append(rows, "("+strings.Join(vals, ", ")+")")
	}
	return "INSERT INTO " + g.table + " VALUES " + strings.Join(rows, ", ")
}

// cell normaliza um valor do minidb para comparar com a saída do SQLite.
func cell(v sql.Value) string {
	switch v.Type {
	case sql.TypeText:
		return "'" + v.Text + "'"
	case sql.TypeBool:
		if v.Bool {
			return "1"
		}
		return "0"
	case sql.TypeFloat:
		return floatCell(v.Float)
	}
	return v.String()
}

func floatCell(f float64) string { return "f" + strconv.FormatFloat(f+0, 'g', -1, 64) } // +0 junta -0 e 0

type fuzzCheck struct {
	stmt string
	want string // resultado do minidb
}

// TestAgainstSQLite roda os mesmos comandos aleatórios no minidb e no SQLite e
// compara todas as consultas. No minidb, índices, checkpoints, vacuums e
// reaberturas aparecem no meio do caminho e não podem mudar nada.
func TestAgainstSQLite(t *testing.T) {
	if _, err := osexec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 não está instalado")
	}
	runs := *sqliteRuns
	if testing.Short() {
		runs = 15
	}
	if *sqliteSeed != 0 {
		againstSQLite(t, *sqliteSeed)
		return
	}
	for seed := int64(1); seed <= int64(runs); seed++ {
		if againstSQLite(t, seed); t.Failed() {
			return
		}
	}
}

func againstSQLite(t *testing.T, seed int64) {
	g := &sqlGen{Rand: rand.New(rand.NewSource(seed)), table: "t"}
	g.cols = []fuzzCol{{"k", fuzzTypes[g.Intn(3)]}}
	for i := range 1 + g.Intn(4) {
		g.cols = append(g.cols, fuzzCol{fmt.Sprintf("c%d", i), fuzzTypes[g.Intn(4)]})
	}
	path := filepath.Join(t.TempDir(), "f.db")
	db, err := engine.Open(path, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := db.Session()
	var history []string
	fatal := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("semente %d: %s\n\n%s;", seed, fmt.Sprintf(format, args...), strings.Join(history, ";\n"))
	}

	mini, lite := []string{}, []string{}
	for i, c := range g.cols {
		pk, notNull := "", ""
		if i == 0 {
			pk, notNull = " PRIMARY KEY", " NOT NULL"
		}
		mini = append(mini, c.name+" "+c.typ.String()+pk)
		lite = append(lite, c.name+" "+c.typ.String()+pk+notNull)
	}
	create := "CREATE TABLE t (" + strings.Join(mini, ", ") + ")"
	history = append(history, create)
	if _, err := s.Exec(create); err != nil {
		fatal("%v", err)
	}
	var script strings.Builder
	fmt.Fprintf(&script, ".mode list\n.headers off\nCREATE TABLE t (%s);\n", strings.Join(lite, ", "))

	var checks []fuzzCheck
	check := func(q string) {
		rs, err := s.Exec(q)
		if err != nil {
			fatal("%s: %v", q, err)
		}
		var b strings.Builder
		for _, row := range rs[0].Rows {
			for _, v := range row {
				b.WriteString(cell(v) + "|")
			}
			b.WriteString("\n")
		}
		checks = append(checks, fuzzCheck{q, b.String()})
		// 17 dígitos bastam para reconstruir qualquer FLOAT.
		cols := []string{}
		for _, c := range g.cols {
			cols = append(cols, c.name)
			if c.typ == sql.TypeFloat {
				cols[len(cols)-1] = fmt.Sprintf("CASE WHEN %s IS NULL THEN 'NULL' ELSE 'f' || printf('%%!.17g', %s) END", c.name, c.name)
			} else {
				cols[len(cols)-1] = fmt.Sprintf("coalesce(CASE typeof(%s) WHEN 'text' THEN '''' || %s || '''' ELSE CAST(%s AS TEXT) END, 'NULL')", c.name, c.name, c.name)
			}
		}
		fmt.Fprintf(&script, ".print @@\n%s;\n", strings.Replace(q, "*", strings.Join(cols, ", "), 1))
	}
	for i := range 60 {
		switch n := g.Intn(20); {
		case n < 9:
			w := g.write()
			history = append(history, w)
			script.WriteString(w + ";\n")
			if _, err := s.Exec(w); errors.Is(err, sql.ErrDuplicateKey) {
				// Dentro de uma transação o minidb a aborta; o SQLite só desfaz o comando.
				if s.InTx() {
					history = append(history, "ROLLBACK")
					script.WriteString("ROLLBACK;\n")
					s.Exec("ROLLBACK")
				}
			} else if err != nil {
				fatal("%s: %v", w, err)
			}
			check("SELECT * FROM t ORDER BY k")
		case n < 16:
			q := g.selectStmt()
			history = append(history, q)
			check(q)
		case n < 18:
			q := "BEGIN"
			if s.InTx() {
				q = g.pick("COMMIT", "ROLLBACK")
			}
			history = append(history, q)
			script.WriteString(q + ";\n")
			if _, err := s.Exec(q); err != nil {
				fatal("%s: %v", q, err)
			}
		case s.InTx():
		case n == 18:
			q := fmt.Sprintf("CREATE INDEX i%d ON t (%s)", i, g.cols[g.Intn(len(g.cols))].name)
			history = append(history, q)
			script.WriteString(q + ";\n")
			if _, err := s.Exec(q); err != nil {
				fatal("%s: %v", q, err)
			}
		default:
			if _, err := db.Vacuum(); err != nil {
				fatal("vacuum: %v", err)
			}
			if g.Intn(2) == 0 {
				s.Close()
				if err := db.Close(); err != nil {
					fatal("close: %v", err)
				}
				if db, err = engine.Open(path, engine.Options{}); err != nil {
					fatal("open: %v", err)
				}
				s = db.Session()
			}
			history = append(history, "-- vacuum")
		}
	}
	if _, err := db.Verify(); err != nil {
		fatal("verify: %v", err)
	}
	s.Close()
	if err := db.Close(); err != nil {
		fatal("close: %v", err)
	}

	cmd := osexec.Command("sqlite3", "-batch", ":memory:")
	cmd.Stdin = strings.NewReader(script.String())
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	_ = cmd.Run() // chaves duplicadas são esperadas e dão código de saída 1
	for _, l := range strings.Split(errOut.String(), "\n") {
		if strings.Contains(l, "rror") && !strings.Contains(l, "UNIQUE constraint failed") {
			fatal("o SQLite recusou um comando: %s", l)
		}
	}
	got := strings.Split(out.String(), "@@\n")[1:]
	if len(got) != len(checks) {
		fatal("%d respostas do SQLite para %d consultas\n%s", len(got), len(checks), errOut.String())
	}
	for i, c := range checks {
		if lite := normalize(got[i]); lite != c.want {
			fatal("consulta %d: %s\nminidb:\n%s\nSQLite:\n%s", i, c.stmt, c.want, lite)
		}
	}
}

// normalize deixa as linhas do SQLite no formato de cell.
func normalize(out string) string {
	var b strings.Builder
	for _, line := range slices.DeleteFunc(strings.Split(out, "\n"), func(l string) bool { return l == "" }) {
		for _, f := range strings.Split(line, "|") {
			if strings.HasPrefix(f, "f") {
				if v, err := strconv.ParseFloat(f[1:], 64); err == nil {
					f = floatCell(v)
				}
			}
			b.WriteString(f + "|")
		}
		b.WriteString("\n")
	}
	return b.String()
}
