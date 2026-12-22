package sql

import (
	"bytes"
	"fmt"
	"strings"
)

// access é o caminho escolhido para ler a tabela.
type access struct {
	name       string // vazio: SeqScan
	index      *Index // nil com name preenchido: a própria chave primária
	column     int    // coluna em cuja ordem as linhas saem
	start, end []byte
	cond       string
}

// plan é um plano de leitura já validado.
type plan struct {
	table  *Table
	access access
	where  Expr // sempre reavaliado por completo sobre cada linha
	sort   []sortKey
	limit  int64
	output []int // colunas projetadas; nil fora de SELECT
}

type sortKey struct {
	column int
	desc   bool
}

// bounds acumula as restrições de uma coluna encontradas no WHERE.
type bounds struct {
	eq         bool
	start, end []byte // sobre a codificação da coluna
	conds      []string
}

func (b *bounds) narrow(start, end []byte, cond string) {
	if start != nil && bytes.Compare(start, b.start) > 0 {
		b.start = start
	}
	if end != nil && (b.end == nil || bytes.Compare(end, b.end) < 0) {
		b.end = end
	}
	b.conds = append(b.conds, cond)
}

var flipped = map[string]string{"=": "=", "<": ">", "<=": ">=", ">": "<", ">=": "<="}

// collectBounds extrai dos termos ligados por AND aqueles da forma
// "coluna op literal" ou "coluna IS NULL".
func collectBounds(e Expr, t *Table, out map[int]*bounds) {
	at := func(col int) *bounds {
		if out[col] == nil {
			out[col] = &bounds{}
		}
		return out[col]
	}
	switch e := e.(type) {
	case *Logical:
		if e.Op == "AND" {
			for _, term := range e.Terms {
				collectBounds(term, t, out)
			}
		}
	case *IsNull:
		if c, ok := e.Operand.(*ColumnRef); ok && !e.Not {
			b := at(c.index)
			b.eq = true
			b.narrow([]byte{keyNull}, []byte{keyValue}, e.String())
		}
	case *Comparison:
		col, okC := e.Left.(*ColumnRef)
		lit, okL := e.Right.(*Literal)
		op := e.Op
		if !okC || !okL {
			col, okC = e.Right.(*ColumnRef)
			lit, okL = e.Left.(*Literal)
			op = flipped[op]
		}
		if !okC || !okL || op == "" || op == "!=" {
			return
		}
		v, ok := exact(lit.Value, t.Columns[col.index].Type)
		if !ok {
			return
		}
		k := appendKey(nil, v)
		// Os limites padrão deixam os NULLs de fora.
		start, end := []byte{keyValue}, []byte{keyValue + 1}
		switch op {
		case "=":
			start, end = k, prefixEnd(k)
			at(col.index).eq = true
		case "<":
			end = k
		case "<=":
			end = prefixEnd(k)
		case ">":
			start = prefixEnd(k)
		case ">=":
			start = k
		}
		at(col.index).narrow(start, end, e.String())
	}
}

// chooseAccess aplica regras fixas, da mais seletiva para a menos: igualdade na
// chave primária, igualdade em índice, intervalo na chave primária, intervalo em
// índice e, sem nada disso, a tabela inteira.
func chooseAccess(t *Table, where Expr) access {
	best := access{column: t.PK}
	bestScore := 0
	bs := map[int]*bounds{}
	if where != nil {
		collectBounds(where, t, bs)
	}
	consider := func(name string, ix *Index, col, eqScore, rangeScore int) {
		b := bs[col]
		if b == nil {
			return
		}
		score := rangeScore
		if b.eq {
			score = eqScore
		}
		if score > bestScore {
			bestScore = score
			best = access{name, ix, col, b.start, b.end, strings.Join(b.conds, " AND ")}
		}
	}
	consider("PRIMARY KEY", nil, t.PK, 4, 2)
	for i := range t.Indexes {
		ix := &t.Indexes[i]
		consider(ix.Name, ix, ix.Column, 3, 1)
	}
	return best
}

func newPlan(t *Table, where Expr) (*plan, error) {
	if err := bindWhere(where, t); err != nil {
		return nil, err
	}
	return &plan{table: t, access: chooseAccess(t, where), where: where, limit: -1}, nil
}

func planSelect(s *Select, t *Table) (*plan, error) {
	p, err := newPlan(t, s.Where)
	if err != nil {
		return nil, err
	}
	p.limit = s.Limit
	if len(s.Columns) == 0 {
		for i := range t.Columns {
			p.output = append(p.output, i)
		}
	}
	for _, name := range s.Columns {
		i, err := t.mustColumn(name)
		if err != nil {
			return nil, err
		}
		p.output = append(p.output, i)
	}
	for _, k := range s.OrderBy {
		i, err := t.mustColumn(k.Column)
		if err != nil {
			return nil, err
		}
		p.sort = append(p.sort, sortKey{i, k.Desc})
	}
	// A varredura já entrega as linhas na ordem da sua coluna e, em um índice,
	// desempata pela chave primária. Ordenar de novo seria desperdício.
	natural := []int{p.access.column, t.PK}
	if p.access.index == nil {
		natural = natural[:1]
	}
	sorted := len(p.sort) <= len(natural) || natural[0] == t.PK
	for i, k := range p.sort {
		if i >= len(natural) {
			break // depois da chave primária, que é única, nada mais desempata
		}
		sorted = sorted && k.column == natural[i] && !k.desc
	}
	if sorted {
		p.sort = nil
	}
	return p, nil
}

// lines descreve o plano, do operador mais externo ao mais interno.
func (p *plan) lines() []string {
	var out []string
	if p.limit >= 0 {
		out = append(out, fmt.Sprintf("Limit (%d)", p.limit))
	}
	if len(p.sort) > 0 {
		keys := make([]string, len(p.sort))
		for i, k := range p.sort {
			keys[i] = p.table.Columns[k.column].Name
			if k.desc {
				keys[i] += " DESC"
			}
		}
		out = append(out, "Sort ("+strings.Join(keys, ", ")+")")
	}
	if p.where != nil {
		out = append(out, "Filter ("+p.where.String()+")")
	}
	if a := p.access; a.name == "" {
		out = append(out, "SeqScan on "+p.table.Name)
	} else {
		out = append(out, fmt.Sprintf("IndexScan using %s on %s (%s)", a.name, p.table.Name, a.cond))
	}
	return out
}
