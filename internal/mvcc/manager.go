package mvcc

import (
	"bytes"
	"errors"
	"fmt"
	"sort"
	"sync"

	"minidb/internal/btree"
	"minidb/internal/pager"
	"minidb/internal/wal"
)

var (
	// ErrWriteConflict: outra transação concorrente escreveu a mesma chave. A
	// transação que o recebe já foi abortada; pode ser repetida do início.
	ErrWriteConflict = errors.New("mvcc: conflito de escrita com transação concorrente")
	ErrTxDone        = errors.New("mvcc: transação já encerrada")
	// ErrFailed: uma falha de E/S deixou o estado em memória não confiável. O
	// banco recusa operações até ser reaberto, quando o WAL o recupera.
	ErrFailed = errors.New("mvcc: banco em estado de falha, reabra-o")
)

// Manager coordena as transações.
//
// Travas, sempre adquiridas nesta ordem:
//
//	commitMu  serializa quem altera páginas: commit, vacuum e checkpoint
//	gate      escritas registram no WAL com RLock; o checkpoint usa Lock para
//	          truncá-lo sem perder registros de transações em andamento
//	mu        estado em memória abaixo; nunca é mantida durante E/S
//
// Leitores só passam por mu, e por um instante, em Begin e no encerramento.
type Manager struct {
	pg  *pager.Pager
	log *wal.Log
	st  *store

	commitMu sync.Mutex
	gate     sync.RWMutex

	mu     sync.Mutex
	lastTS uint64
	nextTx uint64
	active map[*Tx]struct{}
	locks  map[string]*Tx // espaço+chave → transação que a escreveu e ainda não terminou
	guards map[string]*guard
	failed error
}

// guard serializa mudança de esquema contra escritas de dados na mesma tabela.
type guard struct {
	shared     map[*Tx]struct{}
	exclusive  *Tx
	lastShared uint64 // timestamp do último commit que o usou em cada modo
	lastExcl   uint64
}

// NewManager associa-se a um pager e a um log já abertos. Depois disso, o
// chamador deve reaplicar o log com Redo antes de iniciar transações.
func NewManager(pg *pager.Pager, log *wal.Log) (*Manager, error) {
	st, err := openStore(pg)
	if err != nil {
		return nil, err
	}
	m := pg.Meta()
	return &Manager{
		pg: pg, log: log, st: st, lastTS: m.LastCommitTS, nextTx: m.NextTxID,
		active: map[*Tx]struct{}{}, locks: map[string]*Tx{}, guards: map[string]*guard{},
	}, nil
}

// Redo reaplica uma transação confirmada durante a recuperação.
func (m *Manager) Redo(ts uint64, ws []wal.Write) error {
	if err := m.st.apply(ts, ws); err != nil {
		return err
	}
	m.lastTS = max(m.lastTS, ts)
	return nil
}

func (m *Manager) fail(err error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failed == nil {
		m.failed = fmt.Errorf("%w: %w", ErrFailed, err)
	}
	return m.failed
}

// Err devolve a falha definitiva, se houver.
func (m *Manager) Err() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.failed
}

// Begin inicia uma transação que enxerga exatamente o que estava confirmado
// neste instante, mais as próprias escritas.
func (m *Manager) Begin() (*Tx, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.failed != nil {
		return nil, m.failed
	}
	tx := &Tx{m: m, id: m.nextTx, snap: m.lastTS}
	m.nextTx++
	m.active[tx] = struct{}{}
	return tx, nil
}

// lockKey dá a tx a posse da chave até o fim da transação (first-updater-wins).
func (m *Manager) lockKey(tx *Tx, k string) (first bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch owner := m.locks[k]; owner {
	case tx:
		return false, nil
	case nil:
		m.locks[k] = tx
		tx.locks = append(tx.locks, k)
		return true, nil
	default:
		return false, fmt.Errorf("%w (transação %d)", ErrWriteConflict, owner.id)
	}
}

func (m *Manager) lockGuard(tx *Tx, name string, exclusive bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	g := m.guards[name]
	if g == nil {
		g = &guard{shared: map[*Tx]struct{}{}}
		m.guards[name] = g
	}
	busy := (g.exclusive != nil && g.exclusive != tx) || g.lastExcl > tx.snap
	if exclusive {
		_, mine := g.shared[tx]
		busy = busy || g.lastShared > tx.snap || len(g.shared) > 1 || (len(g.shared) == 1 && !mine)
	}
	if busy {
		return fmt.Errorf("%w: esquema de %q em uso", ErrWriteConflict, name)
	}
	if exclusive {
		g.exclusive = tx
	} else {
		g.shared[tx] = struct{}{}
	}
	tx.guards = append(tx.guards, name)
	return nil
}

// finish retira tx do sistema. ts é zero quando ela não confirmou escritas.
func (m *Manager) finish(tx *Tx, ts uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ts != 0 {
		// Publicar aqui, junto com a liberação das travas, faz a transação
		// inteira ficar visível de uma vez.
		m.lastTS = ts
	}
	delete(m.active, tx)
	for _, k := range tx.locks {
		delete(m.locks, k)
	}
	for _, name := range tx.guards {
		g := m.guards[name]
		if g.exclusive == tx {
			g.exclusive = nil
			g.lastExcl = max(g.lastExcl, ts)
		}
		if _, ok := g.shared[tx]; ok {
			delete(g.shared, tx)
			g.lastShared = max(g.lastShared, ts)
		}
	}
	tx.locks, tx.guards = nil, nil
}

func (m *Manager) commit(tx *Tx) error {
	m.commitMu.Lock()
	defer m.commitMu.Unlock()
	if err := m.Err(); err != nil {
		m.finish(tx, 0)
		return err
	}
	m.mu.Lock()
	ts := m.lastTS + 1 // só muda sob commitMu
	m.mu.Unlock()

	err := m.log.Commit(tx.id, ts, tx.logged)
	if err == nil {
		err = m.log.Sync()
	}
	// Daqui em diante a transação está durável. Uma falha antes (resultado
	// incerto) ou ao aplicar (árvore pela metade) só se resolve relendo o WAL.
	if err == nil {
		err = m.st.apply(ts, tx.sortedWrites())
	}
	if err != nil {
		err = m.fail(err)
		m.finish(tx, 0)
		return err
	}
	m.finish(tx, ts)
	return nil
}

// Checkpoint leva todas as páginas sujas ao arquivo de dados e trunca o WAL.
// Transações em andamento continuam: suas escritas são registradas de novo no
// log vazio. Se houver queda nesse intervalo, elas se perdem, o que é correto
// porque nenhuma foi confirmada.
func (m *Manager) Checkpoint() error {
	m.commitMu.Lock()
	defer m.commitMu.Unlock()
	if err := m.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	last, next := m.lastTS, m.nextTx
	m.mu.Unlock()
	m.pg.UpdateMeta(func(meta *pager.Meta) { meta.LastCommitTS, meta.NextTxID = last, next })

	seq, imgs := m.pg.BeginCheckpoint()
	if err := m.log.Checkpoint(seq, imgs); err != nil {
		return m.fail(err)
	}
	if err := m.pg.FinishCheckpoint(imgs); err != nil {
		return m.fail(err)
	}

	m.gate.Lock()
	defer m.gate.Unlock()
	if err := m.log.Truncate(); err != nil {
		return m.fail(err)
	}
	m.mu.Lock()
	txs := make([]*Tx, 0, len(m.active))
	for tx := range m.active {
		txs = append(txs, tx)
	}
	m.mu.Unlock()
	for _, tx := range txs {
		if err := tx.relog(); err != nil {
			return m.fail(err)
		}
	}
	return nil
}

// horizon é o snapshot mais antigo que ainda pode ser lido.
func (m *Manager) horizon() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.lastTS
	for tx := range m.active {
		h = min(h, tx.snap)
	}
	return h
}

const vacuumBatch = 256

// Vacuum remove as versões que nenhuma transação, atual ou futura, pode ler, e
// devolve quantas removeu. Pode rodar junto com leitores e escritores. As
// remoções não precisam de registro lógico no WAL: chegam ao disco pelas imagens
// do próximo checkpoint, e se uma queda as perder, o lixo só volta a existir.
func (m *Manager) Vacuum() (int, error) {
	h := m.horizon() // só cresce, então continua válido durante a operação
	ids, err := m.st.spaces()
	if err != nil {
		return 0, err
	}
	total := 0
	for _, id := range ids {
		t, err := m.st.tree(id, false)
		if err != nil {
			return total, err
		}
		n, err := m.vacuumTree(t, h)
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

func (m *Manager) vacuumTree(t *btree.Tree, horizon uint64) (int, error) {
	removed := 0
	var batch [][]byte
	flush := func() error {
		m.commitMu.Lock()
		defer m.commitMu.Unlock()
		if err := m.Err(); err != nil {
			return err
		}
		for _, k := range batch {
			switch err := t.Delete(k); {
			case err == nil:
				removed++
			case !errors.Is(err, btree.ErrKeyNotFound): // outro Vacuum pode tê-la removido
				return m.fail(err)
			}
		}
		batch = batch[:0]
		return nil
	}

	var cur []byte     // chave (escapada) em análise
	var covered bool   // já vimos a versão visível no horizonte
	var group [][]byte // versões mortas da chave, da mais nova para a mais antiga
	endGroup := func() error {
		// Da mais antiga para a mais nova: enquanto existir versão antiga, o
		// tombstone que a esconde também existe.
		for i := len(group) - 1; i >= 0; i-- {
			batch = append(batch, group[i])
		}
		group = group[:0]
		if len(batch) >= vacuumBatch {
			return flush()
		}
		return nil
	}
	c := t.RangeScan(nil, nil)
	for c.Next() {
		esc, ts, err := splitVersion(c.Key())
		if err != nil {
			return removed, err
		}
		if !bytes.Equal(esc, cur) {
			if err := endGroup(); err != nil {
				return removed, err
			}
			cur, covered = esc, false
		}
		if ts > horizon {
			continue
		}
		_, live, err := decodeVersion(c.Value())
		if err != nil {
			return removed, err
		}
		if covered || !live {
			group = append(group, c.Key())
		}
		covered = true
	}
	if err := c.Err(); err != nil {
		return removed, err
	}
	if err := endGroup(); err != nil {
		return removed, err
	}
	return removed, flush()
}

// Verify confere a integridade física do banco inteiro.
func (m *Manager) Verify() (map[uint32]btree.Report, error) {
	m.commitMu.Lock()
	defer m.commitMu.Unlock()
	if err := m.Err(); err != nil {
		return nil, err
	}
	return m.st.verify()
}

// ActiveTransactions informa quantas transações estão abertas.
func (m *Manager) ActiveTransactions() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.active)
}

func sortWrites(ws []wal.Write) {
	sort.Slice(ws, func(i, j int) bool {
		if ws[i].Space != ws[j].Space {
			return ws[i].Space < ws[j].Space
		}
		return bytes.Compare(ws[i].Key, ws[j].Key) < 0
	})
}
