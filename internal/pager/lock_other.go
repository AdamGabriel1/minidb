//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || windows)

package pager

import (
	"io"
	"os"
)

// lockFile: a biblioteca padrão não oferece trava entre processos nesta
// plataforma, então quem usa o banco deve garantir um único processo.
func lockFile(name string) (io.Closer, error) {
	return os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o600)
}
