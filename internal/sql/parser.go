package sql

import (
	"math"
	"strconv"
	"strings"
)

// maxDepth limita parênteses aninhados: em Go, estourar a pilha derruba o
// processo inteiro, e a entrada não é confiável.
const maxDepth = 500

type parser struct {
	src   string
	toks  []token
	pos   int
	depth int
}

// Parse analisa um ou mais comandos separados por ';'. Cada função abaixo
// corresponde a uma regra da EBNF em docs/ARQUITETURA.md.
func Parse(src string) (stmts []Statement, err error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	p := &parser{src: src, toks: toks}
	for {
		for p.symbol(";") {
		}
		if p.peek().kind == tokEOF {
			return stmts, nil
		}
		s, err := p.statement()
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, s)
		if p.peek().kind != tokEOF && !p.symbol(";") {
			return nil, p.unexpected("';'")
		}
	}
}

func (p *parser) peek() token { return p.toks[p.pos] }

func (p *parser) unexpected(want string) error {
	t := p.peek()
	return syntaxErr(p.src, t.pos, "esperado %s, encontrado %s", want, t)
}

func (p *parser) accept(k tokenKind, text string) bool {
	if t := p.peek(); t.kind == k && t.text == text {
		p.pos++
		return true
	}
	return false
}

func (p *parser) symbol(s string) bool  { return p.accept(tokSymbol, s) }
func (p *parser) keyword(s string) bool { return p.accept(tokKeyword, s) }

// expect consome a sequência de palavras-chave ou símbolos dada.
func (p *parser) expect(words ...string) error {
	for _, w := range words {
		if !p.keyword(w) && !p.symbol(w) {
			return p.unexpected(w)
		}
	}
	return nil
}

func (p *parser) ident(what string) (string, error) {
	if t := p.peek(); t.kind == tokIdent {
		p.pos++
		return t.text, nil
	}
	return "", p.unexpected(what)
}

// list analisa um ou mais itens separados por vírgula.
func (p *parser) list(item func() error) error {
	for {
		if err := item(); err != nil {
			return err
		}
		if !p.symbol(",") {
			return nil
		}
	}
}

func (p *parser) statement() (Statement, error) {
	switch {
	case p.keyword("EXPLAIN"):
		switch p.peek().text {
		case "SELECT", "UPDATE", "DELETE", "INSERT":
			s, err := p.statement()
			return &Explain{s}, err
		}
		return nil, p.unexpected("SELECT, INSERT, UPDATE ou DELETE")
	case p.keyword("CREATE"):
		if p.keyword("TABLE") {
			return p.createTable()
		}
		if p.keyword("INDEX") {
			return p.createIndex()
		}
		return nil, p.unexpected("TABLE ou INDEX")
	case p.keyword("INSERT"):
		return p.insert()
	case p.keyword("SELECT"):
		return p.selectStmt()
	case p.keyword("UPDATE"):
		return p.update()
	case p.keyword("DELETE"):
		return p.delete()
	case p.keyword("BEGIN"):
		return &Begin{}, nil
	case p.keyword("COMMIT"):
		return &Commit{}, nil
	case p.keyword("ROLLBACK"):
		return &Rollback{}, nil
	}
	return nil, p.unexpected("um comando SQL")
}

func (p *parser) createTable() (Statement, error) {
	s := &CreateTable{}
	var err error
	if s.Name, err = p.ident("nome da tabela"); err != nil {
		return nil, err
	}
	if err = p.expect("("); err != nil {
		return nil, err
	}
	err = p.list(func() error {
		name, err := p.ident("nome da coluna")
		if err != nil {
			return err
		}
		c := ColumnDef{Name: name}
		switch {
		case p.keyword("INT"):
			c.Type = TypeInt
		case p.keyword("TEXT"):
			c.Type = TypeText
		case p.keyword("FLOAT"):
			c.Type = TypeFloat
		case p.keyword("BOOL"):
			c.Type = TypeBool
		default:
			return p.unexpected("INT, TEXT, FLOAT ou BOOL")
		}
		if p.keyword("PRIMARY") {
			c.PrimaryKey = true
			if err := p.expect("KEY"); err != nil {
				return err
			}
		}
		s.Columns = append(s.Columns, c)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return s, p.expect(")")
}

func (p *parser) createIndex() (Statement, error) {
	s := &CreateIndex{}
	var err error
	if s.Name, err = p.ident("nome do índice"); err != nil {
		return nil, err
	}
	if err = p.expect("ON"); err != nil {
		return nil, err
	}
	if s.Table, err = p.ident("nome da tabela"); err != nil {
		return nil, err
	}
	if err = p.expect("("); err != nil {
		return nil, err
	}
	if s.Column, err = p.ident("nome da coluna"); err != nil {
		return nil, err
	}
	return s, p.expect(")")
}

func (p *parser) insert() (Statement, error) {
	s := &Insert{}
	err := p.expect("INTO")
	if err != nil {
		return nil, err
	}
	if s.Table, err = p.ident("nome da tabela"); err != nil {
		return nil, err
	}
	if p.symbol("(") {
		if s.Columns, err = p.columnNames(); err != nil {
			return nil, err
		}
		if err = p.expect(")"); err != nil {
			return nil, err
		}
	}
	if err = p.expect("VALUES"); err != nil {
		return nil, err
	}
	err = p.list(func() error {
		if err := p.expect("("); err != nil {
			return err
		}
		var row []Value
		if err := p.list(func() error {
			v, err := p.literal()
			row = append(row, v)
			return err
		}); err != nil {
			return err
		}
		s.Rows = append(s.Rows, row)
		return p.expect(")")
	})
	return s, err
}

func (p *parser) columnNames() (names []string, err error) {
	err = p.list(func() error {
		n, err := p.ident("nome da coluna")
		names = append(names, n)
		return err
	})
	return names, err
}

func (p *parser) selectStmt() (Statement, error) {
	s := &Select{Limit: -1}
	var err error
	if !p.symbol("*") {
		if s.Columns, err = p.columnNames(); err != nil {
			return nil, err
		}
	}
	if err = p.expect("FROM"); err != nil {
		return nil, err
	}
	if s.Table, err = p.ident("nome da tabela"); err != nil {
		return nil, err
	}
	if s.Where, err = p.where(); err != nil {
		return nil, err
	}
	if p.keyword("ORDER") {
		if err = p.expect("BY"); err != nil {
			return nil, err
		}
		if err = p.list(func() error {
			name, err := p.ident("nome da coluna")
			desc := p.keyword("DESC")
			if !desc {
				p.keyword("ASC")
			}
			s.OrderBy = append(s.OrderBy, OrderKey{name, desc})
			return err
		}); err != nil {
			return nil, err
		}
	}
	if p.keyword("LIMIT") {
		t := p.peek()
		if s.Limit, err = strconv.ParseInt(t.text, 10, 64); t.kind != tokNumber || err != nil {
			return nil, p.unexpected("um inteiro não negativo")
		}
		p.pos++
	}
	return s, nil
}

func (p *parser) update() (Statement, error) {
	s := &Update{}
	var err error
	if s.Table, err = p.ident("nome da tabela"); err != nil {
		return nil, err
	}
	if err = p.expect("SET"); err != nil {
		return nil, err
	}
	if err = p.list(func() error {
		name, err := p.ident("nome da coluna")
		if err != nil {
			return err
		}
		if err := p.expect("="); err != nil {
			return err
		}
		v, err := p.primary()
		s.Set = append(s.Set, Assignment{name, v})
		return err
	}); err != nil {
		return nil, err
	}
	s.Where, err = p.where()
	return s, err
}

func (p *parser) delete() (Statement, error) {
	s := &Delete{}
	err := p.expect("FROM")
	if err != nil {
		return nil, err
	}
	if s.Table, err = p.ident("nome da tabela"); err != nil {
		return nil, err
	}
	s.Where, err = p.where()
	return s, err
}

func (p *parser) where() (Expr, error) {
	if !p.keyword("WHERE") {
		return nil, nil
	}
	return p.expr()
}

func (p *parser) expr() (Expr, error) {
	if p.depth++; p.depth > maxDepth {
		return nil, syntaxErr(p.src, p.peek().pos, "expressão aninhada demais")
	}
	defer func() { p.depth-- }()
	return p.logical("OR", func() (Expr, error) { return p.logical("AND", p.comparison) })
}

func (p *parser) logical(op string, operand func() (Expr, error)) (Expr, error) {
	first, err := operand()
	if err != nil {
		return nil, err
	}
	terms := []Expr{first}
	for p.keyword(op) {
		e, err := operand()
		if err != nil {
			return nil, err
		}
		terms = append(terms, e)
	}
	if len(terms) == 1 {
		return first, nil
	}
	return &Logical{op, terms}, nil
}

func (p *parser) comparison() (Expr, error) {
	left, err := p.primary()
	if err != nil {
		return nil, err
	}
	if p.keyword("IS") {
		not := p.keyword("NOT")
		return &IsNull{left, not}, p.expect("NULL")
	}
	if t := p.peek(); t.kind == tokSymbol {
		op := t.text
		switch op {
		case "<>":
			op = "!="
		case "=", "!=", "<", "<=", ">", ">=":
		default:
			return left, nil
		}
		p.pos++
		right, err := p.primary()
		return &Comparison{op, left, right}, err
	}
	return left, nil
}

func (p *parser) primary() (Expr, error) {
	if p.symbol("(") {
		e, err := p.expr()
		if err != nil {
			return nil, err
		}
		return e, p.expect(")")
	}
	if t := p.peek(); t.kind == tokIdent {
		p.pos++
		return &ColumnRef{Name: t.text}, nil
	}
	v, err := p.literal()
	return &Literal{v}, err
}

func (p *parser) literal() (Value, error) {
	switch {
	case p.keyword("NULL"):
		return Value{}, nil
	case p.keyword("TRUE"):
		return Bool(true), nil
	case p.keyword("FALSE"):
		return Bool(false), nil
	}
	if t := p.peek(); t.kind == tokString {
		p.pos++
		return Text(t.text), nil
	}
	sign := ""
	if p.symbol("-") {
		sign = "-"
	} else {
		p.symbol("+")
	}
	t := p.peek()
	if t.kind != tokNumber {
		return Value{}, p.unexpected("um valor")
	}
	p.pos++
	if !strings.ContainsAny(t.text, ".eE") {
		// O sinal entra na conversão para que o menor INT64 seja aceito.
		i, err := strconv.ParseInt(sign+t.text, 10, 64)
		if err != nil {
			return Value{}, syntaxErr(p.src, t.pos, "inteiro fora do intervalo de 64 bits")
		}
		return Int(i), nil
	}
	f, err := strconv.ParseFloat(sign+t.text, 64)
	if err != nil || math.IsInf(f, 0) {
		return Value{}, syntaxErr(p.src, t.pos, "número de ponto flutuante fora do intervalo")
	}
	return Float(f), nil
}
