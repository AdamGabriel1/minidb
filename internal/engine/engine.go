// Package engine une as camadas em um banco utilizável: abre e recupera os
// arquivos, mantém o catálogo e oferece sessões SQL.
package engine

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"sync/atomic"

	"minidb/internal/btree"
	"minidb/internal/mvcc"
	"minidb/internal/pager"
	"minidb/internal/sql"
	"minidb/internal/wal"
)

var ErrClosed = errors.New("engine: banco fechado")

// Options ajusta o banco. O valor zero usa os padrões.
type Options struct {
	// CachePages é o alvo do cache em páginas de 4 KB (padrão 2048, ou 8 MB).
	CachePages int
	// CheckpointBytes é quanto o WAL cresce antes de um checkpoint automático
	// (padrão 4 MB; negativo desativa).
	CheckpointBytes int64
	// FS substitui o sistema de arquivos, para testes.
	FS pager.FS
}

// DB é seguro para uso concorrente. Os arquivos são path, path-wal e path-lock.
type DB struct {
	pg   *pager.Pager
	log  *wal.Log
	mgr  *mvcc.Manager
	lock io.Closer
	rep  wal.Report

	ckptBytes int64
	walBase   atomic.Int64  // tamanho do WAL logo após o último checkpoint
	nextSpace atomic.Uint32 // próximo espaço livre para tabela ou índice

	// closing: cada operação mantém RLock, e Close usa Lock para esperá-las.
	closing sync.RWMutex
	closed  bool
}

// Open abre ou cria o banco, recuperando-o do WAL se a última execução não o
// fechou de forma limpa.
func Open(path string, opts Options) (db *DB, err error) {
	if opts.CachePages <= 0 {
		opts.CachePages = 2048
	}
	if opts.CheckpointBytes == 0 {
		opts.CheckpointBytes = 4 << 20
	}
	fsys := opts.FS
	if fsys == nil {
		fsys = pager.OSFS{}
	}
	db = &DB{ckptBytes: opts.CheckpointBytes}
	var open []io.Closer
	defer func() {
		if err != nil {
			for i := len(open) - 1; i >= 0; i-- {
				open[i].Close()
			}
			db = nil
		}
	}()
	if db.lock, err = fsys.Lock(path + "-lock"); err != nil {
		return
	}
	open = append(open, db.lock)

	walPath := path + "-wal"
	hasDB, err := fsys.Exists(path)
	if err != nil {
		return
	}
	hasWAL, err := fsys.Exists(walPath)
	if err != nil {
		return
	}
	if !hasDB {
		// O WAL só é criado depois do arquivo de dados, logo este caso não vem
		// de uma queda. Prosseguir misturaria o log de um banco com outro.
		if hasWAL {
			err = fmt.Errorf("engine: %s existe sem %s; restaure o arquivo de dados ou remova o WAL", walPath, path)
			return
		}
		if err = pager.Create(fsys, path); err != nil {
			return
		}
	}
	data, err := fsys.Open(path, false)
	if err != nil {
		return
	}
	open = append(open, data)
	wf, err := fsys.Open(walPath, true)
	if err != nil {
		return
	}
	open = append(open, wf)
	if !hasWAL {
		if err = fsys.SyncDir(walPath); err != nil {
			return
		}
	}
	db.log, db.rep, err = wal.Open(wf, func(tail io.Reader) error { return saveTail(fsys, walPath+"-suspeito", tail) })
	if err != nil {
		return
	}
	r := &recovery{db: db, data: data, cache: opts.CachePages}
	if err = db.log.Recover(&db.rep, r); err != nil {
		return
	}
	if err = db.loadCatalog(); err != nil {
		return
	}
	if db.rep.Frames > 0 {
		// Consolida o que foi recuperado e começa com o log vazio.
		if err = db.checkpoint(); err != nil {
			return
		}
	}
	db.walBase.Store(db.log.Size())
	return db, nil
}

// saveTail preserva para inspeção manual uma cauda do WAL que pode conter
// commits atingidos por corrupção de mídia.
func saveTail(fsys pager.FS, name string, tail io.Reader) error {
	f, err := fsys.Open(name, true)
	if err != nil {
		return err
	}
	err = f.Truncate(0)
	if err == nil {
		_, err = io.Copy(io.NewOffsetWriter(f, 0), tail)
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// recovery recebe os efeitos do log (ver wal.Handler). O pager só é aberto
// depois do REDO físico, que pode precisar consertar a própria página meta.
type recovery struct {
	db    *DB
	data  pager.File
	cache int
}

func (r *recovery) RestorePage(img pager.Image) error { return pager.WriteImage(r.data, img) }

func (r *recovery) PagesRestored() error {
	// Sem fsync aqui: o WAL só será truncado pelo checkpoint que encerra a
	// recuperação, e ele sincroniza este mesmo arquivo antes disso.
	var err error
	if r.db.pg, err = pager.Open(r.data, r.cache); err != nil {
		return err
	}
	r.db.mgr, err = mvcc.NewManager(r.db.pg, r.db.log)
	return err
}

func (r *recovery) Redo(ts uint64, ws []wal.Write) error { return r.db.mgr.Redo(ts, ws) }

// enter registra uma operação em andamento; o retorno a encerra.
func (db *DB) enter() (leave func(), err error) {
	db.closing.RLock()
	if db.closed {
		db.closing.RUnlock()
		return nil, ErrClosed
	}
	return db.closing.RUnlock, nil
}

// Recovery informa o que a abertura encontrou no WAL.
func (db *DB) Recovery() wal.Report { return db.rep }

// Close espera as operações em andamento, faz um checkpoint e libera os
// arquivos. Transações ainda abertas são descartadas.
func (db *DB) Close() error {
	db.closing.Lock()
	defer db.closing.Unlock()
	if db.closed {
		return ErrClosed
	}
	db.closed = true
	err := db.mgr.Err()
	if err == nil {
		err = db.mgr.Checkpoint()
	}
	return errors.Join(err, db.log.Close(), db.pg.Close(), db.lock.Close())
}

// Checkpoint grava tudo no arquivo de dados e trunca o WAL.
func (db *DB) Checkpoint() error {
	leave, err := db.enter()
	if err != nil {
		return err
	}
	defer leave()
	return db.checkpoint()
}

func (db *DB) checkpoint() error {
	if err := db.mgr.Checkpoint(); err != nil {
		return err
	}
	db.walBase.Store(db.log.Size())
	return nil
}

func (db *DB) autoCheckpoint() error {
	// Conta a partir da base, porque transações longas são registradas de novo
	// a cada checkpoint e, sozinhas, não devem provocar o próximo.
	if db.ckptBytes < 0 || db.log.Size()-db.walBase.Load() < db.ckptBytes {
		return nil
	}
	return db.checkpoint()
}

// Vacuum remove versões antigas que ninguém mais pode ler e devolve quantas.
func (db *DB) Vacuum() (int, error) {
	leave, err := db.enter()
	if err != nil {
		return 0, err
	}
	defer leave()
	return db.mgr.Vacuum()
}

// Stats devolve contadores do cache e do arquivo.
func (db *DB) Stats() (pager.Stats, error) {
	leave, err := db.enter()
	if err != nil {
		return pager.Stats{}, err
	}
	defer leave()
	return db.pg.Stats(), nil
}

// Verify confere a estrutura física de todas as árvores e páginas e, em um
// snapshot, que cada índice corresponde exatamente às linhas da sua tabela.
func (db *DB) Verify() (map[uint32]btree.Report, error) {
	leave, err := db.enter()
	if err != nil {
		return nil, err
	}
	defer leave()
	reps, err := db.mgr.Verify()
	if err != nil {
		return nil, err
	}
	tx, err := db.mgr.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	st := storage{db, tx}
	tables, err := st.tables()
	if err != nil {
		return nil, err
	}
	for _, t := range tables {
		if err := sql.CheckTable(t, st); err != nil {
			return nil, err
		}
	}
	return reps, nil
}

// Tables lista os esquemas confirmados, em ordem alfabética.
func (db *DB) Tables() ([]*sql.Table, error) {
	leave, err := db.enter()
	if err != nil {
		return nil, err
	}
	defer leave()
	tx, err := db.mgr.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	ts, err := storage{db, tx}.tables()
	sort.Slice(ts, func(i, j int) bool { return ts[i].Name < ts[j].Name })
	return ts, err
}
