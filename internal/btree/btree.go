// Package btree implementa uma B+Tree persistente sobre páginas do pager, com
// chaves e valores de tamanho variável.
//
// Invariantes, todas conferidas por Verify:
//   - chaves estritamente crescentes, dentro dos limites impostos pelos pais;
//   - todas as folhas na mesma profundidade;
//   - a cadeia next leaf visita exatamente as folhas, da esquerda para a direita;
//   - todo nó exceto a raiz ocupa ao menos minFill bytes;
//   - a página raiz nunca muda de id, então ninguém precisa regravar ponteiros
//     para a árvore quando ela cresce ou encolhe.
//
// Um RWMutex por árvore serve de latch: protege a estrutura física durante uma
// operação e nunca é mantido entre operações. Isolamento é papel do mvcc.
package btree

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"minidb/internal/pager"
)

var (
	ErrKeyExists     = errors.New("btree: chave já existe")
	ErrKeyNotFound   = errors.New("btree: chave não encontrada")
	ErrKeyTooLarge   = errors.New("btree: chave grande demais")
	ErrValueTooLarge = errors.New("btree: valor grande demais")
	ErrCorrupt       = errors.New("btree: estrutura corrompida")
)

// Tree é segura para uso concorrente, mas árvores que compartilham um pager
// exigem que as escritas sejam serializadas entre elas (ver pager.Pager).
//
// Se uma escrita falhar com algo diferente de ErrKeyExists, ErrKeyNotFound,
// ErrKeyTooLarge ou ErrValueTooLarge, as páginas em memória podem ter ficado
// pela metade: descarte o pager e recupere pelo WAL.
type Tree struct {
	mu   sync.RWMutex
	pg   *pager.Pager
	root pager.PageID
}

// Create aloca uma árvore vazia.
func Create(pg *pager.Pager) (*Tree, error) {
	p, err := pg.Allocate(pager.TypeLeaf)
	if err != nil {
		return nil, err
	}
	pg.Unpin(p, true)
	return Open(pg, p.ID), nil
}

// Open associa-se a uma árvore existente. Deve haver um único *Tree por raiz,
// porque o latch mora nele.
func Open(pg *pager.Pager, root pager.PageID) *Tree { return &Tree{pg: pg, root: root} }

func (t *Tree) Root() pager.PageID { return t.root }

// ---- leitura ----

// descend chega à folha que cobre key e a devolve fixada.
func (t *Tree) descend(key []byte) (*pager.Page, error) {
	id := t.root
	for {
		p, err := t.pg.Get(id)
		if err != nil {
			return nil, err
		}
		switch p.Type() {
		case pager.TypeLeaf:
			return p, nil
		case pager.TypeInternal:
			id = childAt(p.Data, childFor(p.Data, key))
			t.pg.Unpin(p, false)
		default:
			t.pg.Unpin(p, false)
			return nil, fmt.Errorf("%w: página %d tem tipo %d", ErrCorrupt, id, p.Type())
		}
	}
}

// Get devolve uma cópia do valor, ou ErrKeyNotFound.
func (t *Tree) Get(key []byte) ([]byte, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	p, err := t.descend(key)
	if err != nil {
		return nil, err
	}
	defer t.pg.Unpin(p, false)
	i, ok := lowerBound(p.Data, key)
	if !ok {
		return nil, ErrKeyNotFound
	}
	return t.valueAt(p.Data, i)
}

// Ceiling devolve a primeira entrada com chave >= key.
func (t *Tree) Ceiling(key []byte) (k, v []byte, ok bool, err error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	p, err := t.descend(key)
	if err != nil {
		return nil, nil, false, err
	}
	i, _ := lowerBound(p.Data, key)
	for i >= pageCount(p.Data) {
		next := pageLink(p.Data)
		t.pg.Unpin(p, false)
		if next == 0 {
			return nil, nil, false, nil
		}
		if p, err = t.pg.Get(next); err != nil {
			return nil, nil, false, err
		}
		i = 0
	}
	defer t.pg.Unpin(p, false)
	_, rk, _ := rawCell(p.Data, i)
	if v, err = t.valueAt(p.Data, i); err != nil {
		return nil, nil, false, err
	}
	return bytes.Clone(rk), v, true, nil
}

func (t *Tree) valueAt(b []byte, i int) ([]byte, error) {
	word, _, rest := rawCell(b, i)
	if word&overflowFlag == 0 {
		return append(make([]byte, 0, word), rest[:word]...), nil
	}
	return t.readOverflow(pager.PageID(binary.LittleEndian.Uint32(rest)), int(word&^overflowFlag), nil)
}

// ---- escrita ----

type writeMode uint8

const (
	modePut writeMode = iota
	modeInsert
	modeUpdate
	modeDelete
)

type mutation struct {
	mode     writeMode
	key, val []byte
}

// outcome é o que um filho pede ao pai depois de uma escrita.
type outcome struct {
	right     pager.PageID // novo irmão à direita, se houve divisão
	sep       []byte
	underfull bool
}

// Insert falha com ErrKeyExists se a chave já existir.
func (t *Tree) Insert(key, val []byte) error { return t.write(mutation{modeInsert, key, val}) }

// Update falha com ErrKeyNotFound se a chave não existir.
func (t *Tree) Update(key, val []byte) error { return t.write(mutation{modeUpdate, key, val}) }

// Put insere ou substitui.
func (t *Tree) Put(key, val []byte) error { return t.write(mutation{modePut, key, val}) }

// Delete falha com ErrKeyNotFound se a chave não existir.
func (t *Tree) Delete(key []byte) error { return t.write(mutation{mode: modeDelete, key: key}) }

func (t *Tree) write(m mutation) error {
	if len(m.key) > MaxKey {
		return fmt.Errorf("%w: %d bytes (máximo %d)", ErrKeyTooLarge, len(m.key), MaxKey)
	}
	if len(m.val) > MaxValue {
		return fmt.Errorf("%w: %d bytes (máximo %d)", ErrValueTooLarge, len(m.val), MaxValue)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out, err := t.mutate(t.root, &m)
	switch {
	case err != nil:
		return err
	case out.right != 0:
		return t.growRoot(out)
	case out.underfull:
		return t.shrinkRoot()
	}
	return nil
}

func (t *Tree) mutate(id pager.PageID, m *mutation) (outcome, error) {
	n, err := t.read(id)
	if err != nil {
		return outcome{}, err
	}
	if n.leaf {
		return t.mutateLeaf(id, n, m)
	}
	ci := n.childFor(m.key)
	out, err := t.mutate(n.child(ci), m)
	if err != nil {
		return outcome{}, err
	}
	switch {
	case out.right != 0:
		n.insert(ci+1, innerCell(out.sep, out.right))
	case out.underfull:
		if err := t.rebalance(n, ci); err != nil {
			return outcome{}, err
		}
	default:
		return outcome{}, nil
	}
	return t.store(id, n)
}

func (n *node) search(key []byte) (int, bool) {
	lo, hi := 0, len(n.cells)
	for lo < hi {
		mid := (lo + hi) / 2
		if bytes.Compare(n.cells[mid].key, key) < 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo, lo < len(n.cells) && bytes.Equal(n.cells[lo].key, key)
}

func (n *node) childFor(key []byte) int {
	i, eq := n.search(key)
	if eq {
		return i
	}
	return i - 1
}

func (t *Tree) mutateLeaf(id pager.PageID, n *node, m *mutation) (outcome, error) {
	i, found := n.search(m.key)
	// Os erros esperados saem daqui antes de qualquer página ser tocada.
	if found && m.mode == modeInsert {
		return outcome{}, ErrKeyExists
	}
	if !found && (m.mode == modeUpdate || m.mode == modeDelete) {
		return outcome{}, ErrKeyNotFound
	}
	if found {
		if c := &n.cells[i]; c.word&overflowFlag != 0 {
			if err := t.freeOverflow(pager.PageID(binary.LittleEndian.Uint32(c.val))); err != nil {
				return outcome{}, err
			}
		}
	}
	if m.mode == modeDelete {
		n.remove(i)
		return t.store(id, n)
	}
	c := cell{key: m.key, val: m.val, word: uint32(len(m.val))}
	if c.size() > maxLeafCell {
		first, err := t.writeOverflow(m.val)
		if err != nil {
			return outcome{}, err
		}
		c.val = binary.LittleEndian.AppendUint32(nil, uint32(first))
		c.word |= overflowFlag
	}
	if found {
		n.cells[i] = c
	} else {
		n.insert(i, c)
	}
	return t.store(id, n)
}

func (t *Tree) read(id pager.PageID) (*node, error) {
	p, err := t.pg.Get(id)
	if err != nil {
		return nil, err
	}
	defer t.pg.Unpin(p, false)
	return decode(p)
}

func (t *Tree) save(id pager.PageID, n *node) error {
	p, err := t.pg.Get(id)
	if err != nil {
		return err
	}
	encode(n, p)
	t.pg.Unpin(p, true)
	return nil
}

func (t *Tree) saveNew(n *node) (pager.PageID, error) {
	p, err := t.pg.Allocate(pager.TypeLeaf)
	if err != nil {
		return 0, err
	}
	encode(n, p)
	t.pg.Unpin(p, true)
	return p.ID, nil
}

// store grava n em id, dividindo-o se não couber mais.
func (t *Tree) store(id pager.PageID, n *node) (outcome, error) {
	size := cellsSize(n.cells)
	if size <= usable {
		return outcome{underfull: size < minFill}, t.save(id, n)
	}
	right, sep := n.split()
	rid, err := t.saveNew(right)
	if err != nil {
		return outcome{}, err
	}
	if n.leaf {
		n.link = rid
	}
	return outcome{right: rid, sep: sep}, t.save(id, n)
}

// split deixa em n a metade esquerda e devolve a direita com o separador. Em
// folhas, right herda o link; quem chama encadeia n.link.
func (n *node) split() (right *node, sep []byte) {
	i := splitPoint(n.cells, n.leaf)
	right = &node{leaf: n.leaf, link: n.link}
	if n.leaf {
		sep = shortestSeparator(n.cells[i-1].key, n.cells[i].key)
		right.cells = append(right.cells, n.cells[i:]...)
	} else {
		sep = n.cells[i].key
		right.link = n.cells[i].child()
		right.cells = append(right.cells, n.cells[i+1:]...)
	}
	n.cells = n.cells[:i]
	return right, sep
}

// growRoot trata a divisão da raiz: a metade esquerda muda para uma página nova
// e a raiz, no mesmo id, vira um nó interno com dois filhos.
func (t *Tree) growRoot(out outcome) error {
	left, err := t.read(t.root)
	if err != nil {
		return err
	}
	lid, err := t.saveNew(left)
	if err != nil {
		return err
	}
	return t.save(t.root, &node{link: lid, cells: []cell{innerCell(out.sep, out.right)}})
}

// shrinkRoot elimina um nível quando a raiz interna ficou com um único filho.
func (t *Tree) shrinkRoot() error {
	r, err := t.read(t.root)
	if err != nil || r.leaf || len(r.cells) > 0 {
		return err
	}
	only, err := t.read(r.link)
	if err != nil {
		return err
	}
	if err := t.save(t.root, only); err != nil {
		return err
	}
	return t.pg.Free(r.link)
}

// rebalance corrige o filho ci de n, que ficou abaixo de minFill: funde-o com um
// irmão se os dois couberem em uma página (merge); senão, redistribui as células
// entre eles (borrow).
func (t *Tree) rebalance(n *node, ci int) error {
	ri := max(ci, 0) // índice da célula cujo filho é o nó direito do par
	lid, rid := n.child(ri-1), n.child(ri)
	l, err := t.read(lid)
	if err != nil {
		return err
	}
	r, err := t.read(rid)
	if err != nil {
		return err
	}
	if !l.leaf {
		l.cells = append(l.cells, innerCell(n.cells[ri].key, r.link))
	}
	l.cells = append(l.cells, r.cells...)
	if l.leaf {
		l.link = r.link
	}
	if cellsSize(l.cells) <= usable {
		n.remove(ri)
		if err := t.save(lid, l); err != nil {
			return err
		}
		return t.pg.Free(rid)
	}
	right, sep := l.split()
	if l.leaf {
		l.link = rid
	}
	n.cells[ri].key = sep
	if err := t.save(lid, l); err != nil {
		return err
	}
	return t.save(rid, right)
}

// ---- overflow: u32 próxima | u32 tamanho | dados ----

const (
	overflowData = pager.HeaderSize + 8
	overflowCap  = pager.PageSize - overflowData
)

func (t *Tree) writeOverflow(val []byte) (pager.PageID, error) {
	// Escreve de trás para frente, para que cada página já conheça a próxima.
	next := pager.PageID(0)
	for end := len(val); end > 0; {
		start := (end - 1) / overflowCap * overflowCap
		p, err := t.pg.Allocate(pager.TypeOverflow)
		if err != nil {
			return 0, err
		}
		binary.LittleEndian.PutUint32(p.Data[pager.HeaderSize:], uint32(next))
		binary.LittleEndian.PutUint32(p.Data[pager.HeaderSize+4:], uint32(end-start))
		copy(p.Data[overflowData:], val[start:end])
		t.pg.Unpin(p, true)
		next, end = p.ID, start
	}
	return next, nil
}

// readOverflow remonta o valor. visit, se não nulo, recebe cada página.
func (t *Tree) readOverflow(id pager.PageID, size int, visit func(pager.PageID)) ([]byte, error) {
	out := make([]byte, 0, min(size, MaxValue))
	for id != 0 {
		p, err := t.pg.Get(id)
		if err != nil {
			return nil, err
		}
		n := int(binary.LittleEndian.Uint32(p.Data[pager.HeaderSize+4:]))
		if p.Type() != pager.TypeOverflow || n == 0 || n > overflowCap || len(out)+n > size {
			t.pg.Unpin(p, false)
			return nil, fmt.Errorf("%w: página de overflow %d", ErrCorrupt, id)
		}
		out = append(out, p.Data[overflowData:overflowData+n]...)
		next := pager.PageID(binary.LittleEndian.Uint32(p.Data[pager.HeaderSize:]))
		t.pg.Unpin(p, false)
		if visit != nil {
			visit(id)
		}
		id = next
	}
	if len(out) != size {
		return nil, fmt.Errorf("%w: valor com %d bytes, esperado %d", ErrCorrupt, len(out), size)
	}
	return out, nil
}

func (t *Tree) freeOverflow(id pager.PageID) error {
	for id != 0 {
		p, err := t.pg.Get(id)
		if err != nil {
			return err
		}
		next := pager.PageID(binary.LittleEndian.Uint32(p.Data[pager.HeaderSize:]))
		t.pg.Unpin(p, false)
		if err := t.pg.Free(id); err != nil {
			return err
		}
		id = next
	}
	return nil
}
