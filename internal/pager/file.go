package pager

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// File é o mínimo que o banco exige de um arquivo. Existe como interface para
// que os testes injetem quedas de energia, escritas parciais e falhas de fsync.
type File interface {
	io.ReaderAt
	io.WriterAt
	io.Closer
	Sync() error
	Truncate(size int64) error
	Size() (int64, error)
}

// FS abstrai o sistema de arquivos pelo mesmo motivo.
type FS interface {
	// Open abre para leitura e escrita; com create, cria o arquivo se faltar.
	Open(name string, create bool) (File, error)
	Exists(name string) (bool, error)
	Rename(from, to string) error
	// SyncDir torna duráveis criações e renomeações no diretório de name.
	SyncDir(name string) error
	// Lock obtém exclusividade entre processos até o Close do retorno.
	Lock(name string) (io.Closer, error)
}

// ErrLocked indica que outro processo (ou outra instância) usa o banco.
var ErrLocked = errors.New("pager: banco já aberto por outra instância")

// OSFS é a implementação real, sobre o pacote os.
type OSFS struct{}

type osFile struct{ *os.File }

func (f osFile) Size() (int64, error) {
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func (OSFS) Open(name string, create bool) (File, error) {
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(name, flags, 0o600)
	if err != nil {
		return nil, err
	}
	return osFile{f}, nil
}

func (OSFS) Exists(name string) (bool, error) {
	_, err := os.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (OSFS) Rename(from, to string) error { return os.Rename(from, to) }

func (OSFS) SyncDir(name string) error {
	if runtime.GOOS == "windows" {
		return nil // o Windows não permite fsync em diretórios
	}
	d, err := os.Open(filepath.Dir(name))
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func (OSFS) Lock(name string) (io.Closer, error) { return lockFile(name) }
