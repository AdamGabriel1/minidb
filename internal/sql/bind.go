package sql

import (
	"errors"
	"fmt"
	"math"
)

// ErrSemantic identifica comandos bem formados, mas inválidos para o esquema.
var ErrSemantic = errors.New("erro semântico")

func semErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrSemantic, fmt.Sprintf(format, args...))
}

func (t *Table) mustColumn(name string) (int, error) {
	if i := t.column(name); i >= 0 {
		return i, nil
	}
	return 0, semErr("a coluna %q não existe em %q", name, t.Name)
}

// bind resolve colunas e devolve o tipo da expressão. Depois dele, eval não tem
// como falhar.
func bind(e Expr, t *Table) (Type, error) {
	switch e := e.(type) {
	case *Literal:
		return e.Value.Type, nil
	case *ColumnRef:
		i, err := t.mustColumn(e.Name)
		if err != nil {
			return 0, err
		}
		e.index = i
		return t.Columns[i].Type, nil
	case *Comparison:
		l, err := bind(e.Left, t)
		if err != nil {
			return 0, err
		}
		r, err := bind(e.Right, t)
		if err != nil {
			return 0, err
		}
		if l != r && l != TypeNull && r != TypeNull && !(l.numeric() && r.numeric()) {
			return 0, semErr("não é possível comparar %s com %s em %q", l, r, e)
		}
		return TypeBool, nil
	case *Logical:
		for _, term := range e.Terms {
			if err := bindBool(term, t, e.Op); err != nil {
				return 0, err
			}
		}
		return TypeBool, nil
	case *IsNull:
		_, err := bind(e.Operand, t)
		return TypeBool, err
	}
	return 0, semErr("expressão desconhecida %T", e)
}

func bindBool(e Expr, t *Table, where string) error {
	typ, err := bind(e, t)
	if err == nil && typ != TypeBool && typ != TypeNull {
		err = semErr("%s exige BOOL, mas %q é %s", where, e, typ)
	}
	return err
}

func bindWhere(e Expr, t *Table) error {
	if e == nil {
		return nil
	}
	return bindBool(e, t, "WHERE")
}

// eval calcula e para uma linha, com lógica de três valores: NULL é "desconhecido".
func eval(e Expr, row []Value) Value {
	switch e := e.(type) {
	case *Literal:
		return e.Value
	case *ColumnRef:
		return row[e.index]
	case *IsNull:
		return Bool(eval(e.Operand, row).IsNull() != e.Not)
	case *Comparison:
		l, r := eval(e.Left, row), eval(e.Right, row)
		if l.IsNull() || r.IsNull() {
			return Value{}
		}
		return Bool(holds(e.Op, Compare(l, r)))
	case *Logical:
		// FALSE decide um AND e TRUE decide um OR, mesmo havendo NULL.
		decisive, unknown := e.Op == "OR", false
		for _, t := range e.Terms {
			v := eval(t, row)
			if v.IsNull() {
				unknown = true
			} else if v.Bool == decisive {
				return v
			}
		}
		if unknown {
			return Value{}
		}
		return Bool(!decisive)
	}
	panic(fmt.Sprintf("sql: expressão não validada %T", e))
}

func holds(op string, cmp int) bool {
	switch op {
	case "=":
		return cmp == 0
	case "!=":
		return cmp != 0
	case "<":
		return cmp < 0
	case "<=":
		return cmp <= 0
	case ">":
		return cmp > 0
	}
	return cmp >= 0
}

// matches: só TRUE seleciona a linha; FALSE e NULL a rejeitam.
func matches(e Expr, row []Value) bool {
	if e == nil {
		return true
	}
	v := eval(e, row)
	return v.Type == TypeBool && v.Bool
}

// assignable informa se um valor do tipo from pode ir para uma coluna to. A
// única conversão implícita é INT → FLOAT.
func assignable(from, to Type) bool {
	return from == to || from == TypeNull || (from == TypeInt && to == TypeFloat)
}

func coerce(v Value, to Type) Value {
	if v.Type == TypeInt && to == TypeFloat {
		return Float(float64(v.Int))
	}
	return v
}

// exact converte um literal para o tipo da coluna somente se nenhuma informação
// se perder. É o que permite usá-lo como limite de uma varredura de índice.
func exact(v Value, to Type) (Value, bool) {
	switch {
	case v.Type == to:
		return v, true
	case v.Type == TypeInt && to == TypeFloat:
		f := float64(v.Int)
		return Float(f), cmpIntFloat(v.Int, f) == 0
	case v.Type == TypeFloat && to == TypeInt:
		if v.Float != math.Trunc(v.Float) || v.Float < -(1<<63) || v.Float >= 1<<63 {
			return Value{}, false
		}
		return Int(int64(v.Float)), true
	}
	return Value{}, false
}
