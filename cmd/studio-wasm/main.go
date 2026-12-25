//go:build js

// O studio no navegador: define a função global minidb(nome, json) → json.
package main

import (
	"syscall/js"

	"minidb/internal/studio"
)

func main() {
	s, err := studio.NewMemory()
	if err != nil {
		panic(err)
	}
	js.Global().Set("minidb", js.FuncOf(func(_ js.Value, a []js.Value) any {
		return string(s.Call(a[0].String(), []byte(a[1].String())))
	}))
	select {}
}
