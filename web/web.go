// Package web embute a interface do studio.
package web

import "embed"

//go:embed index.html estilo.css pagina.js api-http.js
var Files embed.FS
