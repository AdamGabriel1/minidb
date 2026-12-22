package sql

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"strings"
)

var ErrDuplicateKey = errors.New("chave primária duplicada")

// Iterator percorre pares chave/valor em ordem.
type Iterator interface {
	Next() bool
	Key() []byte
	Value() []byte
	Err() error
}

// Storage é a visão que uma transação oferece ao executor.
type Storage interface {
	// Table devolve o esquema, ou ErrSemantic se a tabela não existir.
	Table(name string) (*Table, error)
	// AddTable registra uma tabela nova e lhe atribui um espaço.
	AddTable(t *Table) error
	// AddIndex registra um índice em t, atribui-lhe um espaço e impede escritas
	// concorrentes na tabela até o fim da transação.
	AddIndex(t *Table, ix *Index) error
	// WillWrite avisa que o comando vai alterar linhas de t.
	WillWrite(t *Table) error

	Get(space uint32, key []byte) ([]byte, bool, error)
	Put(space uint32, key, val []byte) error
	Delete(space uint32, key []byte) error
	Scan(space uint32, start, end []byte) Iterator
}

// Result é o resultado de um comando.
type Result struct {
	Columns  []string // não vazio somente quando há linhas a mostrar
	Rows     [][]Value
	Affected int
	Message  string
}

// Execute roda um comando que não seja de controle de transação. ErrSemantic
// garante que nada foi alterado em st. Com qualquer outro erro, parte do efeito
// pode já estar lá, e quem chama deve abortar a transação.
func Execute(stmt Statement, st Storage) (*Result, error) {
	switch s := stmt.(type) {
	case *CreateTable:
		return execCreateTable(s, st)
	case *CreateIndex:
		return execCreateIndex(s, st)
	case *Insert:
		return execInsert(s, st)
	case *Select:
		return execSelect(s, st)
	case *Update:
		return execUpdate(s, st)
	case *Delete:
		return execDelete(s, st)
	case *Explain:
		return execExplain(s, st)
	}
	return nil, semErr("comando não suportado aqui: %T", stmt)
}

func execCreateTable(s *CreateTable, st Storage) (*Result, error) {
	t := &Table{Name: s.Name, PK: -1}
	for i, c := range s.Columns {
		if t.column(c.Name) >= 0 {
			return nil, semErr("coluna %q repetida", c.Name)
		}
		if c.PrimaryKey {
			if t.PK >= 0 {
				return nil, semErr("mais de uma PRIMARY KEY em %q", s.Name)
			}
			t.PK = i
		}
		t.Columns = append(t.Columns, Column{c.Name, c.Type})
	}
	if t.PK < 0 {
		return nil, semErr("a tabela %q precisa de uma PRIMARY KEY", s.Name)
	}
	if err := st.AddTable(t); err != nil {
		return nil, err
	}
	return &Result{Message: "tabela criada"}, nil
}

func execCreateIndex(s *CreateIndex, st Storage) (*Result, error) {
	t, err := st.Table(s.Table)
	if err != nil {
		return nil, err
	}
	col, err := t.mustColumn(s.Column)
	if err != nil {
		return nil, err
	}
	ix := Index{Name: s.Name, Column: col}
	if err := st.AddIndex(t, &ix); err != nil {
		return nil, err
	}
	it := st.Scan(t.Space, nil, nil)
	for it.Next() {
		row, err := decodeRow(it.Value(), len(t.Columns))
		if err != nil {
			return nil, err
		}
		if err := st.Put(ix.Space, t.indexKey(ix, row), nil); err != nil {
			return nil, err
		}
	}
	return &Result{Message: "índice criado"}, it.Err()
}

// bindInsert valida todas as linhas e as devolve na ordem das colunas.
func bindInsert(s *Insert, t *Table) ([][]Value, error) {
	target := make([]int, 0, len(t.Columns))
	if len(s.Columns) == 0 {
		for i := range t.Columns {
			target = append(target, i)
		}
	}
	used := map[int]bool{}
	for _, name := range s.Columns {
		i, err := t.mustColumn(name)
		if err != nil {
			return nil, err
		}
		if used[i] {
			return nil, semErr("coluna %q repetida", name)
		}
		used[i] = true
		target = append(target, i)
	}
	rows := make([][]Value, len(s.Rows))
	for r, vals := range s.Rows {
		if len(vals) != len(target) {
			return nil, semErr("a linha %d tem %d valores para %d colunas", r+1, len(vals), len(target))
		}
		row := make([]Value, len(t.Columns))
		for i, v := range vals {
			c := t.Columns[target[i]]
			if !assignable(v.Type, c.Type) {
				return nil, semErr("a coluna %q é %s e não aceita %s", c.Name, c.Type, v.Type)
			}
			row[target[i]] = coerce(v, c.Type)
		}
		if err := checkPK(t, row); err != nil {
			return nil, err
		}
		rows[r] = row
	}
	return rows, nil
}

func checkPK(t *Table, row []Value) error {
	if row[t.PK].IsNull() {
		return semErr("a chave primária %q não pode ser NULL", t.Columns[t.PK].Name)
	}
	return nil
}

func execInsert(s *Insert, st Storage) (*Result, error) {
	t, err := st.Table(s.Table)
	if err != nil {
		return nil, err
	}
	rows, err := bindInsert(s, t)
	if err != nil {
		return nil, err
	}
	if err := st.WillWrite(t); err != nil {
		return nil, err
	}
	for _, row := range rows {
		if err := insertRow(st, t, row); err != nil {
			return nil, err
		}
	}
	return affected("inserida", len(rows)), nil
}

func affected(verb string, n int) *Result {
	if n == 1 {
		return &Result{Affected: n, Message: "1 linha " + verb}
	}
	return &Result{Affected: n, Message: fmt.Sprintf("%d linhas %ss", n, verb)}
}

func insertRow(st Storage, t *Table, row []Value) error {
	k := t.rowKey(row)
	if _, exists, err := st.Get(t.Space, k); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("%w: %s = %s em %q", ErrDuplicateKey, t.Columns[t.PK].Name, row[t.PK].literal(), t.Name)
	}
	if err := st.Put(t.Space, k, encodeRow(row)); err != nil {
		return err
	}
	for _, ix := range t.Indexes {
		if err := st.Put(ix.Space, t.indexKey(ix, row), nil); err != nil {
			return err
		}
	}
	return nil
}

func deleteRow(st Storage, t *Table, row []Value) error {
	if err := st.Delete(t.Space, t.rowKey(row)); err != nil {
		return err
	}
	for _, ix := range t.Indexes {
		if err := st.Delete(ix.Space, t.indexKey(ix, row)); err != nil {
			return err
		}
	}
	return nil
}

// run entrega a fn cada linha que satisfaz o WHERE, até fn devolver false.
func (p *plan) run(st Storage, fn func(row []Value) bool) error {
	t, a := p.table, p.access
	space := t.Space
	if a.index != nil {
		space = a.index.Space
	}
	if a.start != nil && a.end != nil && bytes.Compare(a.start, a.end) >= 0 {
		return nil // condições contraditórias, como x > 5 AND x < 3
	}
	it := st.Scan(space, a.start, a.end)
	for it.Next() {
		data := it.Value()
		if a.index != nil {
			pk, err := skipKey(it.Key(), t.Columns[a.column].Type)
			if err != nil {
				return err
			}
			var ok bool
			if data, ok, err = st.Get(t.Space, pk); err != nil {
				return err
			} else if !ok {
				return fmt.Errorf("%w: o índice %q aponta para uma linha inexistente", errRow, a.name)
			}
		}
		row, err := decodeRow(data, len(t.Columns))
		if err != nil {
			return err
		}
		if matches(p.where, row) && !fn(row) {
			return nil
		}
	}
	return it.Err()
}

func execSelect(s *Select, st Storage) (*Result, error) {
	t, err := st.Table(s.Table)
	if err != nil {
		return nil, err
	}
	p, err := planSelect(s, t)
	if err != nil {
		return nil, err
	}
	res := &Result{}
	for _, c := range p.output {
		res.Columns = append(res.Columns, t.Columns[c].Name)
	}
	if p.limit == 0 {
		return res, nil
	}
	var rows [][]Value
	err = p.run(st, func(row []Value) bool {
		rows = append(rows, row)
		return len(p.sort) > 0 || p.limit < 0 || int64(len(rows)) < p.limit
	})
	if err != nil {
		return nil, err
	}
	if len(p.sort) > 0 {
		sort.SliceStable(rows, func(i, j int) bool {
			for _, k := range p.sort {
				if c := Compare(rows[i][k.column], rows[j][k.column]); c != 0 {
					return (c < 0) != k.desc
				}
			}
			return false
		})
		if p.limit >= 0 && int64(len(rows)) > p.limit {
			rows = rows[:p.limit]
		}
	}
	for _, row := range rows {
		out := make([]Value, len(p.output))
		for i, c := range p.output {
			out[i] = row[c]
		}
		res.Rows = append(res.Rows, out)
	}
	return res, nil
}

type boundSet struct {
	column int
	value  Expr
}

func bindUpdate(s *Update, t *Table) ([]boundSet, *plan, error) {
	sets := make([]boundSet, len(s.Set))
	used := map[int]bool{}
	for i, a := range s.Set {
		c, err := t.mustColumn(a.Column)
		if err != nil {
			return nil, nil, err
		}
		if used[c] {
			return nil, nil, semErr("coluna %q atribuída duas vezes", a.Column)
		}
		used[c] = true
		typ, err := bind(a.Value, t)
		if err != nil {
			return nil, nil, err
		}
		if !assignable(typ, t.Columns[c].Type) {
			return nil, nil, semErr("a coluna %q é %s e não aceita %s", a.Column, t.Columns[c].Type, typ)
		}
		sets[i] = boundSet{c, a.Value}
	}
	p, err := newPlan(t, s.Where)
	return sets, p, err
}

func execUpdate(s *Update, st Storage) (*Result, error) {
	t, err := st.Table(s.Table)
	if err != nil {
		return nil, err
	}
	sets, p, err := bindUpdate(s, t)
	if err != nil {
		return nil, err
	}
	if err := st.WillWrite(t); err != nil {
		return nil, err
	}
	type change struct{ old, new []Value }
	var changes []change
	err = p.run(st, func(row []Value) bool {
		upd := append([]Value(nil), row...)
		for _, a := range sets {
			// Sempre avalia sobre a linha antiga: SET a = b, b = a troca os dois.
			upd[a.column] = coerce(eval(a.value, row), t.Columns[a.column].Type)
		}
		changes = append(changes, change{row, upd})
		return true
	})
	if err != nil {
		return nil, err
	}
	for _, c := range changes {
		if err := checkPK(t, c.new); err != nil {
			return nil, err
		}
	}
	// Linhas que mudam de chave primária saem todas antes de qualquer uma entrar.
	// Assim um UPDATE que permuta chaves não vê duplicatas passageiras.
	var moved [][]Value
	for _, c := range changes {
		if Compare(c.old[t.PK], c.new[t.PK]) != 0 {
			if err := deleteRow(st, t, c.old); err != nil {
				return nil, err
			}
			moved = append(moved, c.new)
			continue
		}
		if err := st.Put(t.Space, t.rowKey(c.new), encodeRow(c.new)); err != nil {
			return nil, err
		}
		for _, ix := range t.Indexes {
			from, to := t.indexKey(ix, c.old), t.indexKey(ix, c.new)
			if bytes.Equal(from, to) {
				continue
			}
			if err := st.Delete(ix.Space, from); err != nil {
				return nil, err
			}
			if err := st.Put(ix.Space, to, nil); err != nil {
				return nil, err
			}
		}
	}
	for _, row := range moved {
		if err := insertRow(st, t, row); err != nil {
			return nil, err
		}
	}
	return affected("atualizada", len(changes)), nil
}

func execDelete(s *Delete, st Storage) (*Result, error) {
	t, err := st.Table(s.Table)
	if err != nil {
		return nil, err
	}
	p, err := newPlan(t, s.Where)
	if err != nil {
		return nil, err
	}
	if err := st.WillWrite(t); err != nil {
		return nil, err
	}
	var rows [][]Value
	if err := p.run(st, func(row []Value) bool {
		rows = append(rows, row)
		return true
	}); err != nil {
		return nil, err
	}
	for _, row := range rows {
		if err := deleteRow(st, t, row); err != nil {
			return nil, err
		}
	}
	return affected("removida", len(rows)), nil
}

// execExplain valida e planeja exatamente como a execução, mas nada executa.
func execExplain(s *Explain, st Storage) (*Result, error) {
	var name string
	switch q := s.Stmt.(type) {
	case *Select:
		name = q.Table
	case *Insert:
		name = q.Table
	case *Update:
		name = q.Table
	case *Delete:
		name = q.Table
	}
	t, err := st.Table(name)
	if err != nil {
		return nil, err
	}
	var p *plan
	var lines []string
	switch q := s.Stmt.(type) {
	case *Select:
		p, err = planSelect(q, t)
	case *Insert:
		_, err = bindInsert(q, t)
		lines = append(lines, fmt.Sprintf("Insert into %s (%d)", t.Name, len(q.Rows)))
	case *Update:
		_, p, err = bindUpdate(q, t)
		lines = append(lines, "Update "+t.Name)
	case *Delete:
		p, err = newPlan(t, q.Where)
		lines = append(lines, "Delete from "+t.Name)
	}
	if err != nil {
		return nil, err
	}
	if p != nil {
		lines = append(lines, p.lines()...)
	}
	res := &Result{Columns: []string{"plano"}}
	for i, l := range lines {
		if i > 0 {
			l = strings.Repeat("  ", i-1) + "-> " + l
		}
		res.Rows = append(res.Rows, []Value{Text(l)})
	}
	return res, nil
}
