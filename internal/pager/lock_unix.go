//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package pager

import (
	"errors"
	"io"
	"os"
	"syscall"
)

// lockFile usa flock(2): o kernel libera a trava se o processo morrer, então um
// crash nunca deixa o banco trancado.
func lockFile(name string) (io.Closer, error) {
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, err
	}
	return f, nil
}
