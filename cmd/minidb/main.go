// Comando minidb: REPL interativo para o banco embarcado.
//
//	minidb arquivo.db            modo interativo
//	minidb arquivo.db < x.sql    executa um roteiro e para no primeiro erro
//	minidb studio arquivo.db     interface web com as estruturas internas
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
	if len(os.Args) != 2 || os.Args[1] == "-h" || os.Args[1] == "--help" {
		fmt.Fprintln(os.Stderr, "uso: minidb <arquivo> | minidb studio <arquivo>")
		os.Exit(2)
	}
	db, err := engine.Open(os.Args[1], engine.Options{})
	if err != nil {
		fmt.Fprintln(os.Stderr, "erro:", err)
		os.Exit(1)
	}
	st, err := os.Stdin.Stat()
	interactive := err == nil && st.Mode()&os.ModeCharDevice != 0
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
