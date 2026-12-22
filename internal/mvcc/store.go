// Package mvcc oferece transações com Snapshot Isolation sobre B+Trees.
//
// Cada versão de cada chave é uma entrada própria na árvore:
//
//	chave  = esc(chave do usuário) | 00 00 | u64 big-endian de ^commitTS
//	valor  = 00 | dados     (versão viva)
//	         01             (tombstone: a chave foi apagada)
//
// Com o timestamp invertido, a versão mais nova vem primeiro. "A versão visível
// no snapshot S" é, então, a primeira entrada a partir de (chave, S).
//
// Escritas não confirmadas vivem só na memória da transação e no WAL. As árvores
// contêm exclusivamente versões confirmadas.
package mvcc

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"minidb/internal/btree"
	"minidb/internal/pager"
	"minidb/internal/wal"
)

const (
	flagLive      = 0
	flagTombstone = 1
	tsSize        = 8
)

// escapeKey codifica k preservando a ordem e sem que uma chave codificada seja
// prefixo de outra: 00 vira 00 FF, e 00 00 termina.
func escapeKey(k []byte) []byte {
	out := make([]byte, 0, len(k)+2+tsSize)
	for _, b := range k {
		if out = append(out, b); b == 0 {
			out = append(out, 0xFF)
		}
	}
	return append(out, 0, 0)
}

func versionKey(k []byte, ts uint64) []byte {
	return binary.BigEndian.AppendUint64(escapeKey(k), ^ts)
}

// splitVersion separa a parte escapada e o timestamp.
func splitVersion(vk []byte) (esc []byte, ts uint64, err error) {
	if len(vk) < tsSize+2 {
		return nil, 0, fmt.Errorf("%w: chave de versão com %d bytes", btree.ErrCorrupt, len(vk))
	}
	n := len(vk) - tsSize
	return vk[:n], ^binary.BigEndian.Uint64(vk[n:]), nil
}

func unescapeKey(esc []byte) []byte {
	out := make([]byte, 0, len(esc))
	for i := 0; i < len(esc)-2; i++ {
		if out = append(out, esc[i]); esc[i] == 0 {
			i++
		}
	}
	return out
}

func decodeVersion(v []byte) (data []byte, live bool, err error) {
	if len(v) == 0 || v[0] > flagTombstone {
		return nil, false, fmt.Errorf("%w: marcador de versão inválido", btree.ErrCorrupt)
	}
	return v[1:], v[0] == flagLive, nil
}

// store mapeia cada espaço (catálogo, tabela ou índice) à sua B+Tree. O mapa
// persistente é ele próprio uma B+Tree, cuja raiz está na página meta.
type store struct {
	pg  *pager.Pager
	dir *btree.Tree

	mu    sync.Mutex
	trees map[uint32]*btree.Tree
}

func openStore(pg *pager.Pager) (*store, error) {
	s := &store{pg: pg, trees: map[uint32]*btree.Tree{}}
	if root := pg.Meta().DirRoot; root != 0 {
		s.dir = btree.Open(pg, root)
		return s, nil
	}
	// Banco novo. Se cair antes do primeiro checkpoint, a próxima abertura
	// passa por aqui de novo.
	dir, err := btree.Create(pg)
	if err != nil {
		return nil, err
	}
	pg.UpdateMeta(func(m *pager.Meta) { m.DirRoot = dir.Root() })
	s.dir = dir
	return s, nil
}

// tree devolve a árvore do espaço, ou nil se ela ainda não existe. create só
// pode ser usado sob a trava de commit.
func (s *store) tree(space uint32, create bool) (*btree.Tree, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.trees[space]; t != nil {
		return t, nil
	}
	key := binary.BigEndian.AppendUint32(nil, space)
	v, err := s.dir.Get(key)
	switch {
	case err == nil && len(v) == 4:
		t := btree.Open(s.pg, pager.PageID(binary.BigEndian.Uint32(v)))
		s.trees[space] = t
		return t, nil
	case err == nil:
		return nil, fmt.Errorf("%w: diretório de árvores", btree.ErrCorrupt)
	case !errors.Is(err, btree.ErrKeyNotFound):
		return nil, err
	case !create:
		return nil, nil
	}
	t, err := btree.Create(s.pg)
	if err != nil {
		return nil, err
	}
	if err := s.dir.Put(key, binary.BigEndian.AppendUint32(nil, uint32(t.Root()))); err != nil {
		return nil, err
	}
	s.trees[space] = t
	return t, nil
}

func (s *store) spaces() ([]uint32, error) {
	var ids []uint32
	c := s.dir.RangeScan(nil, nil)
	for c.Next() {
		ids = append(ids, binary.BigEndian.Uint32(c.Key()))
	}
	return ids, c.Err()
}

// apply materializa uma transação confirmada. Reaplicar o mesmo commit regrava
// as mesmas chaves de versão, daí a idempotência do REDO lógico.
func (s *store) apply(ts uint64, ws []wal.Write) error {
	for _, w := range ws {
		t, err := s.tree(w.Space, true)
		if err != nil {
			return err
		}
		v := []byte{flagTombstone}
		if !w.Delete {
			v = append([]byte{flagLive}, w.Value...)
		}
		if err := t.Put(versionKey(w.Key, ts), v); err != nil {
			return err
		}
	}
	return nil
}

// newest devolve a versão mais nova de key com timestamp <= ts.
func (s *store) newest(space uint32, key []byte, ts uint64) (data []byte, live bool, at uint64, err error) {
	t, err := s.tree(space, false)
	if err != nil || t == nil {
		return nil, false, 0, err
	}
	seek := versionKey(key, ts)
	k, v, ok, err := t.Ceiling(seek)
	if err != nil || !ok {
		return nil, false, 0, err
	}
	esc, at, err := splitVersion(k)
	if err != nil || string(esc) != string(seek[:len(seek)-tsSize]) {
		return nil, false, 0, err
	}
	data, live, err = decodeVersion(v)
	return data, live, at, err
}

// Verify confere cada árvore e que toda página do arquivo pertence a exatamente
// um dono: meta, uma árvore ou a free list.
func (s *store) verify() (map[uint32]btree.Report, error) {
	owner := map[pager.PageID]string{0: "meta"}
	claim := func(ids []pager.PageID, who string) error {
		for _, id := range ids {
			if prev, dup := owner[id]; dup {
				return fmt.Errorf("%w: página %d pertence a %s e a %s", btree.ErrCorrupt, id, prev, who)
			}
			owner[id] = who
		}
		return nil
	}
	free, err := s.pg.FreePages()
	if err != nil {
		return nil, err
	}
	if err := claim(free, "free list"); err != nil {
		return nil, err
	}
	rep, err := s.dir.Verify()
	if err != nil {
		return nil, fmt.Errorf("diretório: %w", err)
	}
	if err := claim(rep.Pages, "diretório"); err != nil {
		return nil, err
	}
	ids, err := s.spaces()
	if err != nil {
		return nil, err
	}
	out := map[uint32]btree.Report{}
	for _, id := range ids {
		t, err := s.tree(id, false)
		if err != nil {
			return nil, err
		}
		if rep, err = t.Verify(); err != nil {
			return nil, fmt.Errorf("espaço %d: %w", id, err)
		}
		if err := claim(rep.Pages, fmt.Sprintf("espaço %d", id)); err != nil {
			return nil, err
		}
		out[id] = rep
	}
	if n := s.pg.Meta().PageCount; uint32(len(owner)) != n {
		return nil, fmt.Errorf("%w: %d de %d páginas sem dono", btree.ErrCorrupt, int(n)-len(owner), n)
	}
	return out, nil
}
