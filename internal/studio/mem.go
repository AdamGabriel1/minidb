package studio

import (
	"io"
	"io/fs"

	"minidb/internal/pager"
)

// memFS guarda os arquivos na memória. Só o Studio o usa, sempre sob a trava dele.
type memFS map[string]*memFile

type memFile struct{ data []byte }

func (m memFS) Open(name string, create bool) (pager.File, error) {
	f := m[name]
	if f == nil {
		if !create {
			return nil, fs.ErrNotExist
		}
		f = &memFile{}
		m[name] = f
	}
	return f, nil
}

func (m memFS) Exists(name string) (bool, error) { return m[name] != nil, nil }

func (m memFS) Rename(from, to string) error {
	m[to] = m[from]
	delete(m, from)
	return nil
}

func (memFS) SyncDir(string) error           { return nil }
func (memFS) Lock(string) (io.Closer, error) { return &memFile{}, nil }

// clone copia os arquivos como um processo morto os deixaria.
func (m memFS) clone() memFS {
	out := memFS{}
	for name, f := range m {
		out[name] = &memFile{append([]byte(nil), f.data...)}
	}
	return out
}

func (f *memFile) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *memFile) WriteAt(p []byte, off int64) (int, error) {
	if end := off + int64(len(p)); end > int64(len(f.data)) {
		f.data = append(f.data, make([]byte, end-int64(len(f.data)))...)
	}
	return copy(f.data[off:], p), nil
}

func (f *memFile) Truncate(size int64) error {
	if size <= int64(len(f.data)) {
		f.data = f.data[:size]
		return nil
	}
	f.data = append(f.data, make([]byte, size-int64(len(f.data)))...)
	return nil
}

func (f *memFile) Size() (int64, error) { return int64(len(f.data)), nil }
func (*memFile) Sync() error            { return nil }
func (*memFile) Close() error           { return nil }
