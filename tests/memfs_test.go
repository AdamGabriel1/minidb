package tests

import (
	"errors"
	"io"
	"io/fs"
	"math/rand"
	"sync"

	"minidb/internal/pager"
)

// memFS é um sistema de arquivos em memória que modela o que uma queda de
// energia pode fazer: tudo que não passou por Sync pode ter chegado ao disco
// inteiro, em parte (por setor de 512 bytes) ou não ter chegado.
type memFS struct {
	mu      sync.Mutex
	names   map[string]*memFile // visão atual do diretório
	durable map[string]*memFile // visão após o último SyncDir
	locks   map[string]bool

	ops    int // operações que alteram o disco, até aqui
	limit  int // a partir da operação limit tudo falha; 0 desativa
	onSync func(name string)
}

type memFile struct {
	fs      *memFS
	name    string
	data    []byte
	synced  []byte
	pending []diskOp
}

type diskOp struct {
	off      int64
	data     []byte
	truncate bool
}

var errPower = errors.New("queda de energia simulada")

func newMemFS() *memFS {
	return &memFS{names: map[string]*memFile{}, durable: map[string]*memFile{}, locks: map[string]bool{}}
}

func (m *memFS) step() error {
	m.ops++
	if m.limit > 0 && m.ops >= m.limit {
		return errPower
	}
	return nil
}

func (m *memFS) Open(name string, create bool) (pager.File, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	f := m.names[name]
	if f == nil {
		if !create {
			return nil, fs.ErrNotExist
		}
		f = &memFile{fs: m, name: name}
		m.names[name] = f
	}
	return f, nil
}

func (m *memFS) Exists(name string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.names[name] != nil, nil
}

func (m *memFS) Rename(from, to string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.step(); err != nil {
		return err
	}
	m.names[to] = m.names[from]
	delete(m.names, from)
	return nil
}

func (m *memFS) SyncDir(string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.step(); err != nil {
		return err
	}
	m.durable = map[string]*memFile{}
	for n, f := range m.names {
		m.durable[n] = f
	}
	return nil
}

type memLock struct {
	m    *memFS
	name string
}

func (l memLock) Close() error {
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	delete(l.m.locks, l.name)
	return nil
}

func (m *memFS) Lock(name string) (io.Closer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locks[name] {
		return nil, pager.ErrLocked
	}
	m.locks[name] = true
	return memLock{m, name}, nil
}

func (f *memFile) ReadAt(p []byte, off int64) (int, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func applyOp(b []byte, op diskOp) []byte {
	if op.truncate {
		if op.off <= int64(len(b)) {
			return b[:op.off:op.off]
		}
		return append(b, make([]byte, op.off-int64(len(b)))...)
	}
	if end := op.off + int64(len(op.data)); end > int64(len(b)) {
		b = append(b, make([]byte, end-int64(len(b)))...)
	}
	copy(b[op.off:], op.data)
	return b
}

func (f *memFile) do(op diskOp) error {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	err := f.fs.step()
	if err != nil && f.fs.ops > f.fs.limit {
		return err // a máquina já está desligada
	}
	// A operação em curso no instante da queda também pode chegar em parte.
	f.pending = append(f.pending, op)
	f.data = applyOp(f.data, op)
	return err
}

func (f *memFile) WriteAt(p []byte, off int64) (int, error) {
	if err := f.do(diskOp{off: off, data: append([]byte(nil), p...)}); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (f *memFile) Truncate(n int64) error { return f.do(diskOp{off: n, truncate: true}) }

func (f *memFile) Sync() error {
	if hook := f.fs.onSync; hook != nil {
		hook(f.name)
	}
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	if err := f.fs.step(); err != nil {
		return err
	}
	f.settle()
	return nil
}

func (f *memFile) settle() {
	for _, op := range f.pending {
		f.synced = applyOp(f.synced, op)
	}
	f.pending = nil
}

func (f *memFile) Size() (int64, error) {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	return int64(len(f.data)), nil
}

func (f *memFile) Close() error { return nil }

// crash devolve um possível estado do disco depois de faltar energia agora.
func (m *memFS) crash(r *rand.Rand) *memFS {
	m.mu.Lock()
	defer m.mu.Unlock()
	names := m.names
	if r.Intn(2) == 0 {
		names = m.durable
	}
	out := newMemFS()
	for n, f := range names {
		b := append([]byte(nil), f.synced...)
		for _, op := range f.pending {
			switch r.Intn(3) {
			case 0: // perdida
			case 1:
				b = applyOp(b, op)
			case 2: // parcial
				if op.truncate {
					continue
				}
				for s := 0; s < len(op.data); s += 512 {
					if r.Intn(2) == 0 {
						b = applyOp(b, diskOp{off: op.off + int64(s), data: op.data[s:min(s+512, len(op.data))]})
					}
				}
			}
		}
		out.names[n] = &memFile{fs: out, name: n, data: b, synced: append([]byte(nil), b...)}
		out.durable[n] = out.names[n]
	}
	return out
}

// kill modela a morte só do processo: o sistema operacional sobrevive, então o
// que foi escrito permanece, com ou sem Sync.
func (m *memFS) kill() *memFS {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := newMemFS()
	for n, f := range m.names {
		b := append([]byte(nil), f.data...)
		out.names[n] = &memFile{fs: out, name: n, data: b, synced: append([]byte(nil), b...)}
		out.durable[n] = out.names[n]
	}
	return out
}
