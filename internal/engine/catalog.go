package engine

import (
	"fmt"

	"minidb/internal/mvcc"
	"minidb/internal/sql"
)

// O catálogo é um espaço MVCC como outro qualquer, então CREATE TABLE e CREATE
// INDEX são transacionais e recuperáveis sem nenhum tratamento especial.
//
//	"t/" + tabela → sql.Table codificado, incluindo seus índices
//	"i/" + índice → nome da tabela (garante nomes de índice únicos)
const (
	catalogSpace   = 1
	firstUserSpace = 16
)

func tableKey(name string) []byte { return []byte("t/" + name) }
func indexKey(name string) []byte { return []byte("i/" + name) }

// loadCatalog descobre o primeiro espaço livre. Um número pego por uma
// transação que abortou pode ser reutilizado após reabrir, porque uma árvore só
// passa a existir quando um commit escreve nela.
func (db *DB) loadCatalog() error {
	tx, err := db.mgr.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tables, err := storage{db, tx}.tables()
	if err != nil {
		return err
	}
	next := uint32(firstUserSpace)
	for _, t := range tables {
		next = max(next, t.Space+1)
		for _, ix := range t.Indexes {
			next = max(next, ix.Space+1)
		}
	}
	db.nextSpace.Store(next)
	return nil
}

// storage adapta uma transação à interface sql.Storage.
type storage struct {
	db *DB
	*mvcc.Tx
}

func (s storage) Scan(space uint32, start, end []byte) sql.Iterator {
	return s.Tx.Scan(space, start, end)
}

func (s storage) tables() ([]*sql.Table, error) {
	var out []*sql.Table
	it := s.Tx.Scan(catalogSpace, []byte("t/"), []byte("t0")) // '0' sucede '/'
	for it.Next() {
		t, err := sql.DecodeTable(it.Value())
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, it.Err()
}

func (s storage) Table(name string) (*sql.Table, error) {
	b, ok, err := s.Get(catalogSpace, tableKey(name))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: a tabela %q não existe", sql.ErrSemantic, name)
	}
	return sql.DecodeTable(b)
}

func (s storage) AddTable(t *sql.Table) error {
	if _, dup, err := s.Get(catalogSpace, tableKey(t.Name)); err != nil {
		return err
	} else if dup {
		return fmt.Errorf("%w: a tabela %q já existe", sql.ErrSemantic, t.Name)
	}
	t.Space = s.db.nextSpace.Add(1) - 1
	return s.Put(catalogSpace, tableKey(t.Name), t.Encode())
}

func (s storage) AddIndex(t *sql.Table, ix *sql.Index) error {
	if _, dup, err := s.Get(catalogSpace, indexKey(ix.Name)); err != nil {
		return err
	} else if dup {
		return fmt.Errorf("%w: o índice %q já existe", sql.ErrSemantic, ix.Name)
	}
	// Uma escrita concorrente, feita com o esquema antigo, não alimentaria o
	// índice novo. Por isso as duas coisas se excluem.
	if err := s.LockExclusive(t.Name); err != nil {
		return err
	}
	ix.Space = s.db.nextSpace.Add(1) - 1
	t.Indexes = append(t.Indexes, *ix)
	if err := s.Put(catalogSpace, indexKey(ix.Name), []byte(t.Name)); err != nil {
		return err
	}
	return s.Put(catalogSpace, tableKey(t.Name), t.Encode())
}

func (s storage) WillWrite(t *sql.Table) error { return s.LockShared(t.Name) }
