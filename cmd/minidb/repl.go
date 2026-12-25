package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"minidb/internal/engine"
	"minidb/internal/sql"
)

const help = `Comandos:
  .tables            lista as tabelas
  .schema [tabela]   mostra os CREATE
  .explain <query>   mostra o plano (igual a EXPLAIN <query>)
  .checkpoint        grava tudo no arquivo de dados e trunca o WAL
  .vacuum            remove versões antigas
  .verify            confere a integridade do banco
  .stats             contadores do cache e do arquivo
  .quit              sai
Comandos SQL terminam com ';' e podem ocupar várias linhas.`

// sessao é uma sessão local ou pela rede.
type sessao interface {
	Exec(query string) ([]*sql.Result, error)
	InTx() bool
	Close()
}

type repl struct {
	db          *engine.DB // nil quando o banco está em outro processo
	s           sessao
	out         io.Writer
	interactive bool
}

func newREPL(db *engine.DB, out io.Writer, interactive bool) *repl {
	return &repl{db: db, s: db.Session(), out: out, interactive: interactive}
}

var errQuit = errors.New("sair")

// run lê até o fim da entrada ou .quit. No modo interativo os erros são exibidos
// e a sessão continua; em um roteiro, o primeiro erro encerra.
func (r *repl) run(in io.Reader) error {
	defer r.s.Close()
	if r.interactive {
		fmt.Fprintln(r.out, "minidb: digite .help para ajuda")
		if r.db == nil {
			// quem abriu o arquivo já viu o aviso de recuperação
		} else if rep := r.db.Recovery(); rep.Committed > 0 || rep.Discarded > 0 || rep.Suspicious {
			fmt.Fprintf(r.out, "recuperado do WAL: %d transações reaplicadas, %d descartadas\n", rep.Committed, rep.Discarded)
			if rep.Suspicious {
				fmt.Fprintln(r.out, "atenção: o WAL tinha um frame corrompido; a cauda foi salva em <arquivo>-wal-suspeito")
			}
		}
	}
	br := bufio.NewReader(in)
	var pending strings.Builder
	for {
		r.prompt(pending.Len() > 0)
		line, readErr := br.ReadString('\n')
		if readErr != nil && readErr != io.EOF {
			return readErr
		}
		err := r.line(&pending, line, readErr == io.EOF)
		if errors.Is(err, errQuit) {
			return nil
		}
		if err != nil {
			if !r.interactive {
				return err
			}
			fmt.Fprintln(r.out, "erro:", err)
		}
		if readErr == io.EOF {
			if r.interactive {
				fmt.Fprintln(r.out)
			}
			return nil
		}
	}
}

func (r *repl) prompt(more bool) {
	switch {
	case !r.interactive:
	case more:
		fmt.Fprint(r.out, "   ...> ")
	case r.s.InTx():
		fmt.Fprint(r.out, "minidb*> ")
	default:
		fmt.Fprint(r.out, "minidb> ")
	}
}

func (r *repl) line(pending *strings.Builder, line string, last bool) error {
	if t := strings.TrimSpace(line); pending.Len() == 0 && strings.HasPrefix(t, ".") {
		return r.command(t)
	}
	pending.WriteString(line)
	q := pending.String()
	if strings.TrimSpace(q) == "" {
		pending.Reset()
		return nil
	}
	if !last && !sql.Complete(q) {
		return nil
	}
	pending.Reset()
	return r.exec(q)
}

func (r *repl) exec(q string) error {
	results, err := r.s.Exec(q)
	for _, res := range results {
		r.print(res)
	}
	return err
}

func (r *repl) command(line string) error {
	name, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	if r.db == nil && slices.Contains([]string{".tables", ".schema", ".checkpoint", ".vacuum", ".verify", ".stats"}, name) {
		return fmt.Errorf("%s só funciona com o arquivo aberto direto", name)
	}
	switch name {
	case ".help":
		fmt.Fprintln(r.out, help)
	case ".quit", ".exit":
		return errQuit
	case ".tables", ".schema":
		tables, err := r.db.Tables()
		if err != nil {
			return err
		}
		found := false
		for _, t := range tables {
			if name == ".tables" {
				fmt.Fprintln(r.out, t.Name)
			} else if arg == "" || strings.EqualFold(arg, t.Name) {
				fmt.Fprintln(r.out, t.Schema())
				found = true
			}
		}
		if name == ".schema" && arg != "" && !found {
			return fmt.Errorf("a tabela %q não existe", arg)
		}
	case ".explain":
		if arg == "" {
			return errors.New("uso: .explain <query>")
		}
		return r.exec("EXPLAIN " + arg)
	case ".checkpoint":
		if err := r.db.Checkpoint(); err != nil {
			return err
		}
		fmt.Fprintln(r.out, "checkpoint concluído")
	case ".vacuum":
		n, err := r.db.Vacuum()
		if err != nil {
			return err
		}
		fmt.Fprintf(r.out, "%d versões removidas\n", n)
	case ".verify":
		reps, err := r.db.Verify()
		if err != nil {
			return err
		}
		fmt.Fprintf(r.out, "íntegro: %d árvores conferidas\n", len(reps))
	case ".stats":
		s, err := r.db.Stats()
		if err != nil {
			return err
		}
		fmt.Fprintf(r.out, "páginas: %d (%d livres)\ncache: %d (%d sujas), %d acertos, %d faltas, %d despejos\ncheckpoint: %d\n",
			s.PageCount, s.FreeCount, s.Cached, s.Dirty, s.Hits, s.Misses, s.Evictions, s.CheckpointSeq)
	default:
		return fmt.Errorf("comando desconhecido %s; use .help", name)
	}
	return nil
}

// display evita que texto armazenado controle o terminal ou quebre a tabela.
func display(v sql.Value) string {
	s := v.String()
	if v.Type == sql.TypeText && strings.ContainsFunc(s, unicode.IsControl) {
		return strconv.Quote(s)
	}
	return s
}

func (r *repl) print(res *sql.Result) {
	if len(res.Columns) == 0 {
		fmt.Fprintln(r.out, res.Message)
		return
	}
	width := make([]int, len(res.Columns))
	for i, c := range res.Columns {
		width[i] = utf8.RuneCountInString(c)
	}
	cells := make([][]string, len(res.Rows))
	for i, row := range res.Rows {
		cells[i] = make([]string, len(row))
		for j, v := range row {
			cells[i][j] = display(v)
			width[j] = max(width[j], utf8.RuneCountInString(cells[i][j]))
		}
	}
	line := func(row []string) {
		var b strings.Builder
		for j, c := range row {
			if j > 0 {
				b.WriteString(" | ")
			}
			b.WriteString(c)
			b.WriteString(strings.Repeat(" ", width[j]-utf8.RuneCountInString(c)))
		}
		fmt.Fprintln(r.out, strings.TrimRight(b.String(), " "))
	}
	line(res.Columns)
	sep := make([]string, len(width))
	for i, w := range width {
		sep[i] = strings.Repeat("-", w)
	}
	fmt.Fprintln(r.out, strings.Join(sep, "-+-"))
	for _, row := range cells {
		line(row)
	}
	unit := "linhas"
	if len(cells) == 1 {
		unit = "linha"
	}
	fmt.Fprintf(r.out, "(%d %s)\n", len(cells), unit)
}
