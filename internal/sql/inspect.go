package sql

import (
	"encoding/binary"
	"math"
	"strings"
)

// DescribeKey mostra uma chave codificada por appendKey com os tipos dados.
// Aceita chaves cortadas, como os separadores dos nós internos: números são
// completados com zeros, o que dá o menor valor possível.
func DescribeKey(b []byte, types ...Type) string {
	var parts []string
	for _, t := range types {
		if len(b) == 0 {
			break
		}
		v, rest := describeOne(b, t)
		parts = append(parts, v.String())
		b = rest
	}
	return strings.Join(parts, " · ")
}

func describeOne(b []byte, t Type) (Value, []byte) {
	if b[0] == keyNull {
		return Value{}, b[1:]
	}
	if t == TypeText {
		var s []byte
		for i := 1; i < len(b); i++ {
			if b[i] == 0 {
				if i+1 >= len(b) {
					break
				}
				if i++; b[i] == 0 {
					return Text(string(s)), b[i+1:]
				}
				s = append(s, 0)
				continue
			}
			s = append(s, b[i])
		}
		return Text(string(s)), nil
	}
	n := 9
	if t == TypeBool {
		n = 2
	}
	full := make([]byte, n)
	rest := b[copy(full, b):]
	if t == TypeBool {
		return Bool(full[1] == 1), rest
	}
	u := binary.BigEndian.Uint64(full[1:])
	if t == TypeInt {
		return Int(int64(u ^ 1<<63)), rest
	}
	if u>>63 == 1 {
		u &^= 1 << 63
	} else {
		u = ^u
	}
	return Float(math.Float64frombits(u)), rest
}

// DecodeRow lê uma linha armazenada na árvore da tabela.
func (t *Table) DecodeRow(b []byte) ([]Value, error) { return decodeRow(b, len(t.Columns)) }
