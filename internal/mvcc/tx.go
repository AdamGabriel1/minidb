package mvcc

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"

	"minidb/internal/btree"
	"minidb/internal/wal"
)

// Tx deve ser usada por uma goroutine de cada vez.
//
// Snapshot Isolation permite write skew: duas transações que leem as mesmas
// linhas e escrevem linhas diferentes podem ambas confirmar.
type Tx struct {
	m    *Manager
	id   uint64
	snap uint64
	done bool

	// Alterados só com m.gate em RLock (ou, no relog, em Lock).
	writes map[uint32]map[string]wal.Write
	begun  bool
	logged int // WRITEs desta transação presentes no WAL atual

	// Alterados só com m.mu.
	locks  []string
	guards []string
}

func (tx *Tx) ID() uint64       { return tx.id }
func (tx *Tx) Snapshot() uint64 { return tx.snap }

func (tx *Tx) check() error {
	if tx.done {
		return ErrTxDone
	}
	return tx.m.Err()
}

// Get devolve o valor visível para a transação.
func (tx *Tx) Get(space uint32, key []byte) (val []byte, ok bool, err error) {
	if err := tx.check(); err != nil {
		return nil, false, err
	}
	if w, mine := tx.writes[space][string(key)]; mine {
		return w.Value, !w.Delete, nil
	}
	val, live, _, err := tx.m.st.newest(space, key, tx.snap)
	return val, live, err
}

// Put grava a chave. Em caso de ErrWriteConflict a transação já sai abortada.
func (tx *Tx) Put(space uint32, key, val []byte) error {
	return tx.write(wal.Write{Space: space, Key: bytes.Clone(key), Value: bytes.Clone(val)})
}

// Delete apaga a chave; apagar uma chave inexistente não é erro.
func (tx *Tx) Delete(space uint32, key []byte) error {
	return tx.write(wal.Write{Space: space, Key: bytes.Clone(key), Delete: true})
}

func (tx *Tx) write(w wal.Write) error {
	if err := tx.check(); err != nil {
		return err
	}
	// Rejeita agora o que a árvore recusaria depois do COMMIT.
	if n := len(escapeKey(w.Key)) + tsSize; n > btree.MaxKey {
		return fmt.Errorf("%w: %d bytes codificados (máximo %d)", btree.ErrKeyTooLarge, n, btree.MaxKey)
	}
	if len(w.Value) >= btree.MaxValue {
		return fmt.Errorf("%w: %d bytes", btree.ErrValueTooLarge, len(w.Value))
	}
	k := string(binary.BigEndian.AppendUint32(nil, w.Space)) + string(w.Key)
	first, err := tx.m.lockKey(tx, k)
	if err != nil {
		return tx.abortWith(err)
	}
	if first {
		// Com a trava na mão ninguém mais confirma esta chave, então basta ver
		// se alguém o fez entre o nosso snapshot e agora.
		_, _, at, err := tx.m.st.newest(w.Space, w.Key, ^uint64(0))
		if err != nil {
			return tx.abortWith(err)
		}
		if at > tx.snap {
			return tx.abortWith(fmt.Errorf("%w: chave alterada após o snapshot", ErrWriteConflict))
		}
	}
	if err := tx.record(w); err != nil {
		return tx.abortWith(tx.m.fail(err))
	}
	return nil
}

// record aplica a regra write-ahead: primeiro o log, depois o estado.
func (tx *Tx) record(w wal.Write) error {
	tx.m.gate.RLock()
	defer tx.m.gate.RUnlock()
	if !tx.begun {
		if err := tx.m.log.Begin(tx.id); err != nil {
			return err
		}
		tx.begun = true
	}
	if err := tx.m.log.Write(tx.id, w); err != nil {
		return err
	}
	tx.logged++
	if tx.writes == nil {
		tx.writes = map[uint32]map[string]wal.Write{}
	}
	if tx.writes[w.Space] == nil {
		tx.writes[w.Space] = map[string]wal.Write{}
	}
	tx.writes[w.Space][string(w.Key)] = w
	return nil
}

// relog regrava a transação no WAL recém-truncado. Exige m.gate em Lock.
func (tx *Tx) relog() error {
	if !tx.begun {
		return nil
	}
	if err := tx.m.log.Begin(tx.id); err != nil {
		return err
	}
	ws := tx.sortedWrites()
	for _, w := range ws {
		if err := tx.m.log.Write(tx.id, w); err != nil {
			return err
		}
	}
	tx.logged = len(ws)
	return nil
}

func (tx *Tx) sortedWrites() []wal.Write {
	var ws []wal.Write
	for _, space := range tx.writes {
		for _, w := range space {
			ws = append(ws, w)
		}
	}
	sortWrites(ws)
	return ws
}

// LockShared declara que a transação vai escrever dados sob o esquema name.
func (tx *Tx) LockShared(name string) error { return tx.lockGuard(name, false) }

// LockExclusive declara que a transação vai mudar o esquema name. Falha se
// houver escrita de dados concorrente, e a impede até o fim da transação.
func (tx *Tx) LockExclusive(name string) error { return tx.lockGuard(name, true) }

func (tx *Tx) lockGuard(name string, exclusive bool) error {
	if err := tx.check(); err != nil {
		return err
	}
	if err := tx.m.lockGuard(tx, name, exclusive); err != nil {
		return tx.abortWith(err)
	}
	return nil
}

// Commit torna a transação durável e visível. Se devolver ErrFailed, o resultado
// é incerto e só será conhecido ao reabrir o banco.
func (tx *Tx) Commit() error {
	if err := tx.check(); err != nil {
		tx.Rollback()
		return err
	}
	tx.done = true
	if !tx.begun {
		tx.m.finish(tx, 0)
		return nil
	}
	return tx.m.commit(tx)
}

// Rollback descarta a transação. Chamá-lo depois do fim não tem efeito.
func (tx *Tx) Rollback() {
	if tx.done {
		return
	}
	tx.done = true
	tx.m.gate.RLock()
	if tx.begun {
		// O ABORT só poupa trabalho à recuperação. Se não puder ser gravado, a
		// falta do COMMIT já basta, e a falha do log fica registrada nele.
		_ = tx.m.log.Abort(tx.id)
	}
	tx.begun, tx.writes, tx.logged = false, nil, 0
	tx.m.gate.RUnlock()
	tx.m.finish(tx, 0)
}

func (tx *Tx) abortWith(err error) error {
	tx.Rollback()
	return err
}

// Iterator percorre chaves visíveis em ordem.
type Iterator struct {
	tx   *Tx
	cur  *btree.Cursor // nil se o espaço não existe
	last []byte        // última chave (escapada) já resolvida

	treeKey, treeVal []byte
	treeOK           bool

	own []wal.Write // escritas próprias no intervalo, ordenadas

	key, val []byte
	err      error
}

// Scan percorre [start, end) do espaço. As escritas próprias são copiadas agora:
// o que a transação gravar durante a iteração não aparece nela, e assim um
// UPDATE nunca reencontra a linha que acabou de mover.
func (tx *Tx) Scan(space uint32, start, end []byte) *Iterator {
	it := &Iterator{tx: tx}
	if it.err = tx.check(); it.err != nil {
		return it
	}
	for _, w := range tx.writes[space] {
		if bytes.Compare(w.Key, start) >= 0 && (end == nil || bytes.Compare(w.Key, end) < 0) {
			it.own = append(it.own, w)
		}
	}
	sort.Slice(it.own, func(i, j int) bool { return bytes.Compare(it.own[i].Key, it.own[j].Key) < 0 })
	t, err := tx.m.st.tree(space, false)
	if err != nil {
		it.err = err
		return it
	}
	if t != nil {
		var lo, hi []byte
		if start != nil {
			lo = escapeKey(start)
		}
		if end != nil {
			hi = escapeKey(end)
		}
		it.cur = t.RangeScan(lo, hi)
		it.advanceTree()
	}
	return it
}

// advanceTree vai até a próxima chave com versão viva no snapshot.
func (it *Iterator) advanceTree() {
	it.treeOK = false
	for it.cur.Next() {
		esc, ts, err := splitVersion(it.cur.Key())
		if err != nil {
			it.err = err
			return
		}
		if ts > it.tx.snap || bytes.Equal(esc, it.last) {
			continue
		}
		it.last = esc
		data, live, err := decodeVersion(it.cur.Value())
		if err != nil {
			it.err = err
			return
		}
		if live {
			it.treeKey, it.treeVal, it.treeOK = unescapeKey(esc), data, true
			return
		}
	}
	it.err = it.cur.Err()
}

// Next avança e informa se há entrada. Ao receber false, confira Err.
func (it *Iterator) Next() bool {
	if it.err == nil && it.tx.done {
		it.err = ErrTxDone
	}
	for it.err == nil {
		cmp := 1 // >0: a próxima é da árvore; <=0: é própria
		switch {
		case len(it.own) == 0 && !it.treeOK:
			return false
		case len(it.own) > 0 && it.treeOK:
			cmp = bytes.Compare(it.own[0].Key, it.treeKey)
		case len(it.own) > 0:
			cmp = -1
		}
		if cmp > 0 {
			it.key, it.val = it.treeKey, it.treeVal
			it.advanceTree()
			return true // um erro no avanço aparece no próximo Next
		}
		w := it.own[0]
		it.own = it.own[1:]
		if cmp == 0 {
			it.advanceTree()
		}
		if !w.Delete {
			it.key, it.val = w.Key, w.Value
			return true
		}
	}
	return false
}

func (it *Iterator) Key() []byte   { return it.key }
func (it *Iterator) Value() []byte { return it.val }
func (it *Iterator) Err() error    { return it.err }
