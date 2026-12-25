// Package rede dá acesso ao banco por TCP. Cada linha enviada é um JSON
// {"sql": "..."} e cada linha recebida é uma Resposta. Uma conexão é uma sessão:
// fechá-la desfaz a transação aberta.
package rede

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"

	"minidb/internal/engine"
	"minidb/internal/sql"
)

const maxPedido = 32 << 20 // cabe uma linha do banco com o maior valor aceito

type pedido struct {
	SQL *string `json:"sql"`
}

// Resultado é o efeito de um comando. INT e FLOAT viram números JSON.
type Resultado struct {
	Colunas  []string `json:"colunas,omitempty"`
	Linhas   [][]any  `json:"linhas,omitempty"`
	Afetadas int      `json:"afetadas"`
	Mensagem string   `json:"mensagem,omitempty"`
}

// Resposta traz os resultados até o primeiro erro, se houver.
type Resposta struct {
	Resultados []Resultado `json:"resultados"`
	Erro       string      `json:"erro,omitempty"`
	Transacao  bool        `json:"transacao"` // há uma transação aberta
}

// Escutar abre a porta. Só aceita endereço desta máquina, porque o protocolo não
// tem senha nem criptografia.
func Escutar(addr string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return nil, fmt.Errorf("%s não é um endereço local; para acessar de outra máquina, use um túnel SSH", addr)
	}
	return net.Listen("tcp", addr)
}

// Servir atende até ln ser fechado e então encerra as conexões abertas, desfazendo
// o que não foi confirmado.
func Servir(ln net.Listener, db *engine.DB) error {
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		abertas = map[net.Conn]bool{}
	)
	defer func() {
		mu.Lock()
		for c := range abertas {
			c.Close()
		}
		mu.Unlock()
		wg.Wait()
	}()
	for {
		c, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			return err
		}
		mu.Lock()
		abertas[c] = true
		mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			atender(c, db)
			mu.Lock()
			delete(abertas, c)
			mu.Unlock()
		}()
	}
}

func atender(c net.Conn, db *engine.DB) {
	defer c.Close()
	s := db.Session()
	defer s.Close()
	in := bufio.NewScanner(c)
	in.Buffer(nil, maxPedido)
	out := json.NewEncoder(c)
	for in.Scan() {
		var p pedido
		// Fecha na primeira linha inválida: um site aberto no navegador consegue
		// mandar um POST para cá, e o corpo dele não pode chegar a ser executado.
		if json.Unmarshal(in.Bytes(), &p) != nil || p.SQL == nil {
			out.Encode(Resposta{Erro: `pedido inválido: envie uma linha {"sql": "..."}`})
			return
		}
		rs, err := s.Exec(*p.SQL)
		r := Resposta{Resultados: []Resultado{}, Transacao: s.InTx()}
		if err != nil {
			r.Erro = err.Error()
		}
		for _, x := range rs {
			r.Resultados = append(r.Resultados, paraRede(x))
		}
		if out.Encode(r) != nil {
			return
		}
	}
	if errors.Is(in.Err(), bufio.ErrTooLong) {
		out.Encode(Resposta{Erro: "pedido grande demais"})
	}
}

func paraRede(r *sql.Result) Resultado {
	out := Resultado{Colunas: r.Columns, Afetadas: r.Affected, Mensagem: r.Message}
	for _, row := range r.Rows {
		linha := make([]any, len(row))
		for i, v := range row {
			switch v.Type {
			case sql.TypeInt:
				linha[i] = v.Int
			case sql.TypeFloat:
				linha[i] = v.Float
			case sql.TypeText:
				linha[i] = v.Text
			case sql.TypeBool:
				linha[i] = v.Bool
			}
		}
		out.Linhas = append(out.Linhas, linha)
	}
	return out
}

// Cliente é uma sessão remota. Não serve para uso simultâneo.
type Cliente struct {
	c   net.Conn
	in  *bufio.Reader
	emT bool
}

func Conectar(addr string) (*Cliente, error) {
	c, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &Cliente{c: c, in: bufio.NewReader(c)}, nil
}

func (c *Cliente) Close()     { c.c.Close() }
func (c *Cliente) InTx() bool { return c.emT }

// Exec tem o mesmo contrato de engine.Session.Exec.
func (c *Cliente) Exec(query string) ([]*sql.Result, error) {
	b, err := json.Marshal(pedido{&query})
	if err != nil {
		return nil, err
	}
	if _, err := c.c.Write(append(b, '\n')); err != nil {
		return nil, fmt.Errorf("conexão perdida: %w", err)
	}
	line, err := c.in.ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("conexão perdida: %w", err)
	}
	var r Resposta
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber() // float64 perderia dígitos de um INT grande
	if err := d.Decode(&r); err != nil {
		return nil, err
	}
	c.emT = r.Transacao
	var out []*sql.Result
	for _, x := range r.Resultados {
		res := &sql.Result{Columns: x.Colunas, Affected: x.Afetadas, Message: x.Mensagem}
		for _, linha := range x.Linhas {
			row := make([]sql.Value, len(linha))
			for i, v := range linha {
				row[i] = daRede(v)
			}
			res.Rows = append(res.Rows, row)
		}
		out = append(out, res)
	}
	if r.Erro != "" {
		return out, errors.New(r.Erro)
	}
	return out, nil
}

func daRede(v any) sql.Value {
	switch v := v.(type) {
	case string:
		return sql.Text(v)
	case bool:
		return sql.Bool(v)
	case json.Number:
		if !strings.ContainsAny(v.String(), ".eE") {
			if i, err := v.Int64(); err == nil {
				return sql.Int(i)
			}
		}
		f, _ := v.Float64()
		return sql.Float(f)
	}
	return sql.Value{}
}
