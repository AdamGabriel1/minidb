// Package sql implementa a camada de consultas: lexer, parser descendente
// recursivo, validação semântica, planejador e executor.
package sql

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Type é o tipo de uma coluna ou expressão. TypeNull é o tipo do literal NULL.
type Type uint8

const (
	TypeNull Type = iota
	TypeInt
	TypeText
	TypeFloat
	TypeBool
)

func (t Type) String() string {
	names := [...]string{"NULL", "INT", "TEXT", "FLOAT", "BOOL"}
	if int(t) < len(names) {
		return names[t]
	}
	return "?"
}

func (t Type) numeric() bool { return t == TypeInt || t == TypeFloat }

// Value é um valor SQL. O valor zero é NULL.
type Value struct {
	Type  Type
	Int   int64
	Float float64
	Text  string
	Bool  bool
}

func Int(v int64) Value     { return Value{Type: TypeInt, Int: v} }
func Float(v float64) Value { return Value{Type: TypeFloat, Float: v} }
func Text(v string) Value   { return Value{Type: TypeText, Text: v} }
func Bool(v bool) Value     { return Value{Type: TypeBool, Bool: v} }

func (v Value) IsNull() bool { return v.Type == TypeNull }

// String formata para exibição. Texto sai sem aspas.
func (v Value) String() string {
	switch v.Type {
	case TypeInt:
		return strconv.FormatInt(v.Int, 10)
	case TypeFloat:
		return strconv.FormatFloat(v.Float, 'g', -1, 64)
	case TypeText:
		return v.Text
	case TypeBool:
		return strings.ToUpper(strconv.FormatBool(v.Bool))
	}
	return "NULL"
}

// literal formata como literal SQL do mesmo tipo.
func (v Value) literal() string {
	s := v.String()
	switch {
	case v.Type == TypeText:
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	case v.Type == TypeFloat && !strings.ContainsAny(s, ".e"):
		return s + ".0" // sem isso, 2.0 seria relido como INT
	}
	return s
}

func cmpOrdered[T int64 | float64 | string](a, b T) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// Compare ordena dois valores não nulos de tipos compatíveis. A comparação entre
// INT e FLOAT é exata, inclusive além de 2^53. NULL vem antes de tudo; esse caso
// só importa para ORDER BY, porque os operadores tratam NULL antes.
func Compare(a, b Value) int {
	switch {
	case a.IsNull() || b.IsNull():
		return cmpOrdered(int64(min(a.Type, 1)), int64(min(b.Type, 1)))
	case a.Type == TypeInt && b.Type == TypeInt:
		return cmpOrdered(a.Int, b.Int)
	case a.Type == TypeFloat && b.Type == TypeFloat:
		return cmpOrdered(a.Float, b.Float)
	case a.Type == TypeInt && b.Type == TypeFloat:
		return cmpIntFloat(a.Int, b.Float)
	case a.Type == TypeFloat && b.Type == TypeInt:
		return -cmpIntFloat(b.Int, a.Float)
	case a.Type == TypeText:
		return cmpOrdered(a.Text, b.Text)
	}
	return cmpOrdered(boolInt(a.Bool), boolInt(b.Bool))
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func cmpIntFloat(i int64, f float64) int {
	const two63 = 1 << 63
	if f >= two63 {
		return -1
	}
	if f < -two63 {
		return 1
	}
	t := math.Trunc(f)
	if c := cmpOrdered(i, int64(t)); c != 0 {
		return c
	}
	return cmpOrdered(t, f)
}

// ---- codificação de chaves (preserva a ordem) ----

// Marcadores: NULL ordena antes de qualquer valor.
const (
	keyNull  = 0x00
	keyValue = 0x01
)

// appendKey codifica v de forma que a ordem dos bytes seja a ordem dos valores.
// Valores de uma mesma coluna têm sempre o mesmo tipo, então ele não é gravado.
// Nenhuma codificação é prefixo de outra.
func appendKey(b []byte, v Value) []byte {
	if v.IsNull() {
		return append(b, keyNull)
	}
	b = append(b, keyValue)
	switch v.Type {
	case TypeInt:
		return binary.BigEndian.AppendUint64(b, uint64(v.Int)^(1<<63))
	case TypeFloat:
		f := v.Float
		if f == 0 {
			f = 0 // -0.0 e +0.0 são iguais, logo precisam da mesma chave
		}
		u := math.Float64bits(f)
		if u>>63 == 1 {
			u = ^u
		} else {
			u |= 1 << 63
		}
		return binary.BigEndian.AppendUint64(b, u)
	case TypeText:
		for i := 0; i < len(v.Text); i++ {
			if b = append(b, v.Text[i]); v.Text[i] == 0 {
				b = append(b, 0xFF)
			}
		}
		return append(b, 0, 0)
	}
	return append(b, byte(boolInt(v.Bool)))
}

var errRow = errors.New("sql: linha ou chave armazenada está corrompida")

// skipKey devolve o que vem depois do primeiro valor codificado em b.
func skipKey(b []byte, t Type) ([]byte, error) {
	if len(b) == 0 {
		return nil, errRow
	}
	if b[0] == keyNull {
		return b[1:], nil
	}
	n := 9
	switch t {
	case TypeBool:
		n = 2
	case TypeText:
		for n = 1; n+1 < len(b); n++ {
			if b[n] == 0 {
				if n++; b[n] == 0 {
					return b[n+1:], nil
				}
			}
		}
		return nil, errRow
	}
	if len(b) < n {
		return nil, errRow
	}
	return b[n:], nil
}

// prefixEnd é o menor valor maior que toda chave começada por b.
func prefixEnd(b []byte) []byte {
	out := append([]byte(nil), b...)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i]++; out[i] != 0 {
			return out[:i+1]
		}
	}
	return nil
}

// ---- codificação de linhas: para cada coluna, u8 tipo + dados ----

func encodeRow(row []Value) []byte {
	var b []byte
	for _, v := range row {
		b = append(b, byte(v.Type))
		switch v.Type {
		case TypeInt:
			b = binary.AppendVarint(b, v.Int)
		case TypeFloat:
			b = binary.LittleEndian.AppendUint64(b, math.Float64bits(v.Float))
		case TypeText:
			b = appendString(b, v.Text)
		case TypeBool:
			b = append(b, byte(boolInt(v.Bool)))
		}
	}
	return b
}

func appendString(b []byte, s string) []byte {
	return append(binary.AppendUvarint(b, uint64(len(s))), s...)
}

// reader decodifica com um único ponto de verificação de erro.
type reader struct {
	b   []byte
	bad bool
}

func (r *reader) take(n uint64) []byte {
	if r.bad || n > uint64(len(r.b)) {
		r.bad = true
		return nil
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

func (r *reader) byte() byte {
	if b := r.take(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *reader) uvarint() uint64 {
	v, n := binary.Uvarint(r.b)
	r.take(uint64(max(n, 0)))
	r.bad = r.bad || n <= 0
	return v
}

func (r *reader) string() string { return string(r.take(r.uvarint())) }

func decodeRow(b []byte, cols int) ([]Value, error) {
	r := reader{b: b}
	row := make([]Value, cols)
	for i := range row {
		switch t := Type(r.byte()); t {
		case TypeNull:
		case TypeInt:
			v, n := binary.Varint(r.b)
			r.take(uint64(max(n, 0)))
			r.bad = r.bad || n <= 0
			row[i] = Int(v)
		case TypeFloat:
			if p := r.take(8); p != nil {
				row[i] = Float(math.Float64frombits(binary.LittleEndian.Uint64(p)))
			}
		case TypeText:
			row[i] = Text(r.string())
		case TypeBool:
			row[i] = Bool(r.byte() != 0)
		default:
			r.bad = true
		}
	}
	if r.bad || len(r.b) != 0 {
		return nil, errRow
	}
	return row, nil
}

// ---- esquema ----

type Column struct {
	Name string
	Type Type
}

type Index struct {
	Name   string
	Column int
	Space  uint32
}

// Table descreve uma tabela. As linhas ficam na árvore Space, com a chave
// primária codificada como chave. Cada índice é outra árvore, com entradas
// (valor da coluna, chave primária) → vazio.
type Table struct {
	Name    string
	Space   uint32
	PK      int
	Columns []Column
	Indexes []Index
}

func (t *Table) column(name string) int {
	for i, c := range t.Columns {
		if c.Name == name {
			return i
		}
	}
	return -1
}

func (t *Table) rowKey(row []Value) []byte { return appendKey(nil, row[t.PK]) }

func (t *Table) indexKey(ix Index, row []Value) []byte {
	return appendKey(appendKey(nil, row[ix.Column]), row[t.PK])
}

// Schema devolve os comandos que recriam a tabela e seus índices.
func (t *Table) Schema() string {
	var b strings.Builder
	fmt.Fprintf(&b, "CREATE TABLE %s (", t.Name)
	for i, c := range t.Columns {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s %s", c.Name, c.Type)
		if i == t.PK {
			b.WriteString(" PRIMARY KEY")
		}
	}
	b.WriteString(");")
	for _, ix := range t.Indexes {
		fmt.Fprintf(&b, "\nCREATE INDEX %s ON %s (%s);", ix.Name, t.Name, t.Columns[ix.Column].Name)
	}
	return b.String()
}

// Encode serializa o esquema para o catálogo.
func (t *Table) Encode() []byte {
	b := appendString(nil, t.Name)
	b = binary.AppendUvarint(b, uint64(t.Space))
	b = binary.AppendUvarint(b, uint64(t.PK))
	b = binary.AppendUvarint(b, uint64(len(t.Columns)))
	for _, c := range t.Columns {
		b = append(appendString(b, c.Name), byte(c.Type))
	}
	b = binary.AppendUvarint(b, uint64(len(t.Indexes)))
	for _, ix := range t.Indexes {
		b = appendString(b, ix.Name)
		b = binary.AppendUvarint(b, uint64(ix.Column))
		b = binary.AppendUvarint(b, uint64(ix.Space))
	}
	return b
}

func DecodeTable(b []byte) (*Table, error) {
	r := reader{b: b}
	t := &Table{Name: r.string(), Space: uint32(r.uvarint()), PK: int(r.uvarint())}
	for n := r.uvarint(); n > 0 && !r.bad; n-- {
		t.Columns = append(t.Columns, Column{r.string(), Type(r.byte())})
	}
	for n := r.uvarint(); n > 0 && !r.bad; n-- {
		t.Indexes = append(t.Indexes, Index{r.string(), int(r.uvarint()), uint32(r.uvarint())})
	}
	if r.bad || t.PK >= len(t.Columns) {
		return nil, errRow
	}
	return t, nil
}
