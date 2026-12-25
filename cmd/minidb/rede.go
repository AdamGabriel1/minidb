package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"minidb/internal/engine"
	"minidb/internal/rede"
)

const redeAddr = "127.0.0.1:5480"

// runServe abre o banco e o atende por TCP até Ctrl+C.
func runServe(path, addr string) (err error) {
	ln, err := rede.Escutar(addr)
	if err != nil {
		return err
	}
	db, err := engine.Open(path, engine.Options{})
	if err != nil {
		ln.Close()
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	sinal := make(chan os.Signal, 1)
	signal.Notify(sinal, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sinal
		ln.Close()
	}()
	fmt.Printf("%s em %s (Ctrl+C encerra)\n", path, ln.Addr())
	return rede.Servir(ln, db)
}

func runConnect(addr string, in io.Reader, out io.Writer, interactive bool) error {
	c, err := rede.Conectar(addr)
	if err != nil {
		return err
	}
	r := &repl{s: c, out: out, interactive: interactive}
	return r.run(in)
}
