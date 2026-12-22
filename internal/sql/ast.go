package sql

import "strings"

// Statement é qualquer comando SQL.
type Statement interface{ statement() }

type ColumnDef struct {
	Name       string
	Type       Type
	PrimaryKey bool
}

type CreateTable struct {
	Name    string
	Columns []ColumnDef
}

type CreateIndex struct{ Name, Table, Column string }

type Insert struct {
	Table   string
	Columns []string // vazio: todas, na ordem da tabela
	Rows    [][]Value
}

type OrderKey struct {
	Column string
	Desc   bool
}

type Select struct {
	Columns []string // vazio: *
	Table   string
	Where   Expr // nil: sem filtro
	OrderBy []OrderKey
	Limit   int64 // -1: sem limite
}

type Assignment struct {
	Column string
	Value  Expr
}

type Update struct {
	Table string
	Set   []Assignment
	Where Expr
}

type Delete struct {
	Table string
	Where Expr
}

type Begin struct{}
type Commit struct{}
type Rollback struct{}

type Explain struct{ Stmt Statement }

func (*CreateTable) statement() {}
func (*CreateIndex) statement() {}
func (*Insert) statement()      {}
func (*Select) statement()      {}
func (*Update) statement()      {}
func (*Delete) statement()      {}
func (*Begin) statement()       {}
func (*Commit) statement()      {}
func (*Rollback) statement()    {}
func (*Explain) statement()     {}

// Expr é uma expressão. String produz SQL equivalente.
type Expr interface{ String() string }

type Literal struct{ Value Value }

type ColumnRef struct {
	Name  string
	index int // preenchido pela validação semântica
}

type Comparison struct {
	Op          string // = != < <= > >=
	Left, Right Expr
}

// Logical é AND ou OR com dois ou mais operandos. A forma n-ária mantém a árvore
// rasa mesmo em cadeias longas.
type Logical struct {
	Op    string
	Terms []Expr
}

type IsNull struct {
	Operand Expr
	Not     bool
}

func (e *Literal) String() string    { return e.Value.literal() }
func (e *ColumnRef) String() string  { return e.Name }
func (e *Comparison) String() string { return paren(e.Left) + " " + e.Op + " " + paren(e.Right) }

func (e *Logical) String() string {
	parts := make([]string, len(e.Terms))
	for i, t := range e.Terms {
		parts[i] = t.String()
		if _, nested := t.(*Logical); nested {
			parts[i] = "(" + parts[i] + ")"
		}
	}
	return strings.Join(parts, " "+e.Op+" ")
}

func (e *IsNull) String() string {
	if e.Not {
		return paren(e.Operand) + " IS NOT NULL"
	}
	return paren(e.Operand) + " IS NULL"
}

func paren(e Expr) string {
	switch e.(type) {
	case *Literal, *ColumnRef:
		return e.String()
	}
	return "(" + e.String() + ")"
}
