#!/bin/sh
# Monta em dist/ o playground que roda inteiro no navegador.
set -eu
cd "$(dirname "$0")/.."
rm -rf dist
mkdir dist
cp web/index.html web/estilo.css web/pagina.js web/api.js dist/
GOOS=js GOARCH=wasm go build -trimpath -ldflags='-s -w' -o dist/minidb.wasm ./cmd/studio-wasm
raiz=$(go env GOROOT)
# o arquivo mudou de pasta no Go 1.24
cp "$raiz/lib/wasm/wasm_exec.js" dist/ 2>/dev/null || cp "$raiz/misc/wasm/wasm_exec.js" dist/
sed -i 's|<!-- wasm -->|<script src="wasm_exec.js"></script>|' dist/index.html
