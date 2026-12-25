// Comando minidb: REPL interativo para o banco embarcado.
//
//	minidb arquivo.db            modo interativo
//	minidb arquivo.db < x.sql    executa um roteiro e para no primeiro erro
//	minidb studio arquivo.db     interface web com as estruturas internas
//	minidb serve arquivo.db [endereço]   atende por TCP, só nesta máquina
//	minidb connect [endereço]            modo interativo pela rede
package main

import (
	"fmt"
	"os"

	"minidb/internal/engine"
)

func main() {
	if len(os.Args) == 3 && os.Args[1] == "studio" {
		if err := runStudio(os.Args[2]); err != nil {
			fmt.Fprintln(os.Stderr, "erro:", err)
			os.Exit(1)
		}
		return
	}
	st, err := os.Stdin.Stat()
	interactive := err == nil && st.Mode()&os.ModeCharDevice != 0
	if n := len(os.Args); n > 1 && (os.Args[1] == "serve" && (n == 3 || n == 4) || os.Args[1] == "connect" && n <= 3) {
		addr := redeAddr
		if os.Args[1] == "serve" {
			if n == 4 {
				addr = os.Args[3]
			}
			err = runServe(os.Args[2], addr)
		} else {
			if n == 3 {
				addr = os.Args[2]
			}
			err = runConnect(addr, os.Stdin, os.Stdout, interactive)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "erro:", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) != 2 || os.Args[1] == "-h" || os.Args[1] == "--help" {
		fmt.Fprintln(os.Stderr, "uso: minidb <arquivo> | minidb studio <arquivo> | minidb serve <arquivo> [endereço] | minidb connect [endereço]")
		os.Exit(2)
	}
	db, err := engine.Open(os.Args[1], engine.Options{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "erro:", err)
		os.Exit(1)
	}
	runErr := newREPL(db, os.Stdout, interactive).run(os.Stdin)
	if err := db.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "erro ao fechar:", err)
		os.Exit(1)
	}
	if runErr != nil {
		fmt.Fprintln(os.Stderr, "erro:", runErr)
		os.Exit(1)
	}
}
