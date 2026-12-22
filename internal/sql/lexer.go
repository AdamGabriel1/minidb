package sql

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ErrSyntax identifica qualquer erro léxico ou sintático.
var ErrSyntax = errors.New("erro de sintaxe")

type tokenKind uint8

const (
	tokEOF     tokenKind = iota
	tokIdent             // text já em minúsculas
	tokKeyword           // text já em maiúsculas
	tokNumber
	tokString // text sem aspas e com '' resolvido
	tokSymbol
)

type token struct {
	kind tokenKind
	text string
	pos  int
}

func (t token) String() string {
	if t.kind == tokEOF {
		return "fim da entrada"
	}
	return fmt.Sprintf("%q", t.text)
}

var keywords = map[string]bool{}

func init() {
	for _, k := range strings.Fields(`CREATE TABLE INDEX ON PRIMARY KEY INSERT INTO VALUES
		SELECT FROM WHERE ORDER BY ASC DESC LIMIT UPDATE SET DELETE AND OR IS NOT NULL TRUE FALSE
		BEGIN COMMIT ROLLBACK EXPLAIN INT TEXT FLOAT BOOL`) {
		keywords[k] = true
	}
}

func syntaxErr(src string, pos int, format string, args ...any) error {
	line := 1 + strings.Count(src[:pos], "\n")
	col := 1 + utf8.RuneCountInString(src[strings.LastIndexByte(src[:pos], '\n')+1:pos])
	return fmt.Errorf("%w na linha %d, coluna %d: %s", ErrSyntax, line, col, fmt.Sprintf(format, args...))
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isIdent(r rune, first bool) bool {
	return r == '_' || unicode.IsLetter(r) || (!first && unicode.IsDigit(r))
}

func lex(src string) ([]token, error) {
	var out []token
	for i := 0; ; {
		// Espaços e comentários "--".
		for i < len(src) {
			if strings.HasPrefix(src[i:], "--") {
				if nl := strings.IndexByte(src[i:], '\n'); nl >= 0 {
					i += nl
				} else {
					i = len(src)
				}
			} else if r, n := utf8.DecodeRuneInString(src[i:]); unicode.IsSpace(r) {
				i += n
			} else {
				break
			}
		}
		if i >= len(src) {
			return append(out, token{tokEOF, "", len(src)}), nil
		}
		start := i
		r, _ := utf8.DecodeRuneInString(src[i:])
		switch {
		case src[i] == '\'':
			var b strings.Builder
			for i++; ; i++ {
				if i >= len(src) {
					return nil, syntaxErr(src, start, "texto sem aspas de fechamento")
				}
				if src[i] == '\'' {
					if i+1 >= len(src) || src[i+1] != '\'' {
						i++
						break
					}
					i++
				}
				b.WriteByte(src[i])
			}
			out = append(out, token{tokString, b.String(), start})
		case isDigit(src[i]) || (src[i] == '.' && i+1 < len(src) && isDigit(src[i+1])):
			i = scanNumber(src, i)
			if r, _ := utf8.DecodeRuneInString(src[i:]); i < len(src) && (isIdent(r, false) || r == '.') {
				return nil, syntaxErr(src, start, "número malformado")
			}
			out = append(out, token{tokNumber, src[start:i], start})
		case isIdent(r, true):
			for i < len(src) {
				r, n := utf8.DecodeRuneInString(src[i:])
				if !isIdent(r, false) {
					break
				}
				i += n
			}
			word := src[start:i]
			if up := strings.ToUpper(word); keywords[up] {
				out = append(out, token{tokKeyword, up, start})
			} else {
				out = append(out, token{tokIdent, strings.ToLower(word), start})
			}
		default:
			n := 1
			if i+1 < len(src) {
				switch src[i : i+2] {
				case "!=", "<=", ">=", "<>":
					n = 2
				}
			}
			if n == 1 && !strings.ContainsRune("(),;*=<>-+", r) {
				return nil, syntaxErr(src, start, "caractere inesperado %q", r)
			}
			i += n
			out = append(out, token{tokSymbol, src[start:i], start})
		}
	}
}

func scanNumber(src string, i int) int {
	digits := func() {
		for i < len(src) && isDigit(src[i]) {
			i++
		}
	}
	digits()
	if i < len(src) && src[i] == '.' {
		i++
		digits()
	}
	if i < len(src) && (src[i] == 'e' || src[i] == 'E') {
		j := i + 1
		if j < len(src) && (src[j] == '+' || src[j] == '-') {
			j++
		}
		if j < len(src) && isDigit(src[j]) {
			i = j
			digits()
		}
	}
	return i
}

// Complete informa se src termina um comando, isto é, se há um ';' fora de texto
// e de comentário depois do último token. O REPL usa isso para saber quando
// parar de pedir linhas.
func Complete(src string) bool {
	toks, err := lex(src)
	if err != nil {
		// Texto ainda aberto pede mais linhas; outros erros o parser relata.
		return strings.Count(src, "'")%2 == 0
	}
	return len(toks) == 1 || toks[len(toks)-2].text == ";" && toks[len(toks)-2].kind == tokSymbol
}
