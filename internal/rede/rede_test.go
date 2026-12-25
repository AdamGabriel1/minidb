package rede

import (
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"minidb/internal/engine"
)

func servidor(t *testing.T) (addr string, parar func()) {
	db, err := engine.Open(filepath.Join(t.TempDir(), "a.db"), engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := Escutar("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fim := make(chan error, 1)
	go func() { fim <- Servir(ln, db) }()
	return ln.Addr().String(), func() {
		ln.Close()
		select {
		case err := <-fim:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("o servidor não encerrou")
		}
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	}
}

func TestSessoesPelaRede(t *testing.T) {
	addr, parar := servidor(t)
	defer parar()
	a, err := Conectar(addr)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := Conectar(addr)
	defer b.Close()
	exec := func(c *Cliente, q, want string) {
		t.Helper()
		rs, err := c.Exec(q)
		got := ""
		if err != nil {
			got = "erro: " + err.Error()
		} else if r := rs[len(rs)-1]; len(r.Columns) > 0 {
			for _, row := range r.Rows {
				for _, v := range row {
					got += v.String() + "|"
				}
			}
		} else {
			got = r.Message
		}
		if !strings.HasPrefix(got, want) {
			t.Fatalf("%s: %q, quer %q", q, got, want)
		}
	}
	exec(a, "CREATE TABLE t (id INT PRIMARY KEY, x FLOAT, s TEXT, b BOOL)", "tabela criada")
	exec(a, "INSERT INTO t VALUES (9223372036854775807, 2.5, 'é\n1', TRUE), (1, NULL, '', FALSE)", "2 linhas")
	exec(b, "SELECT * FROM t ORDER BY id DESC", "9223372036854775807|2.5|é\n1|TRUE|1|NULL||FALSE|")
	exec(a, "BEGIN; DELETE FROM t", "2 linhas")
	if !a.InTx() || b.InTx() {
		t.Fatal("cada conexão tem a sua transação")
	}
	a.Close() // cair no meio desfaz a transação
	exec(b, "SELECT id FROM t ORDER BY id", "1|9223372036854775807|")
	exec(b, "SELECT nada FROM t", "erro: ")
	exec(b, "BEGIN", "transação iniciada") // parar() precisa funcionar com ela aberta
}

func TestNavegadorNaoExecutaSQL(t *testing.T) {
	addr, parar := servidor(t)
	defer parar()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	io.WriteString(c, "POST / HTTP/1.1\r\nHost: x\r\n\r\n{\"sql\":\"CREATE TABLE invadida (id INT PRIMARY KEY)\"}\n")
	io.ReadAll(c)
	b, _ := Conectar(addr)
	defer b.Close()
	if _, err := b.Exec("SELECT * FROM invadida"); err == nil {
		t.Fatal("o corpo do POST foi executado")
	}
}

func TestSoEnderecoLocal(t *testing.T) {
	for _, addr := range []string{":0", "0.0.0.0:0", "192.168.0.1:0"} {
		if ln, err := Escutar(addr); err == nil {
			ln.Close()
			t.Errorf("%s deveria ser recusado", addr)
		}
	}
}
