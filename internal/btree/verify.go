package btree

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"minidb/internal/pager"
)

// Report é o resultado de Verify.
type Report struct {
	Depth, Leaves, Internals, Overflows, Keys int
	Pages                                     []pager.PageID // todas as páginas da árvore
}

// Verify percorre a árvore inteira e confere todas as invariantes do pacote.
func (t *Tree) Verify() (Report, error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	v := verifier{t: t, seen: map[pager.PageID]bool{}}
	if err := v.walk(t.root, nil, nil, 1); err != nil {
		return v.rep, err
	}
	// Ponteiros irmãos: cada folha aponta para a seguinte na ordem em que a
	// descida pelos pais as encontrou, e a última aponta para zero.
	for i, l := range v.leaves {
		want := pager.PageID(0)
		if i+1 < len(v.leaves) {
			want = v.leaves[i+1].id
		}
		if l.next != want {
			return v.rep, fmt.Errorf("%w: folha %d aponta para %d, esperado %d", ErrCorrupt, l.id, l.next, want)
		}
	}
	return v.rep, nil
}

type leafRef struct{ id, next pager.PageID }

type verifier struct {
	t      *Tree
	rep    Report
	seen   map[pager.PageID]bool
	leaves []leafRef
}

func (v *verifier) visit(id pager.PageID) error {
	if v.seen[id] {
		return fmt.Errorf("%w: página %d alcançada duas vezes", ErrCorrupt, id)
	}
	v.seen[id] = true
	v.rep.Pages = append(v.rep.Pages, id)
	return nil
}

// walk confere a subárvore de id, cujas chaves devem estar em [lo, hi).
func (v *verifier) walk(id pager.PageID, lo, hi []byte, depth int) error {
	if err := v.visit(id); err != nil {
		return err
	}
	n, err := v.t.read(id)
	if err != nil {
		return err
	}
	size := cellsSize(n.cells)
	if size > usable {
		return fmt.Errorf("%w: nó %d ocupa %d bytes", ErrCorrupt, id, size)
	}
	if id != v.t.root && size < minFill {
		return fmt.Errorf("%w: nó %d ocupa só %d bytes (mínimo %d)", ErrCorrupt, id, size, minFill)
	}
	if !n.leaf && len(n.cells) == 0 {
		return fmt.Errorf("%w: nó interno %d sem separadores", ErrCorrupt, id)
	}
	for i := range n.cells {
		k := n.cells[i].key
		if i > 0 && bytes.Compare(n.cells[i-1].key, k) >= 0 {
			return fmt.Errorf("%w: nó %d fora de ordem na célula %d", ErrCorrupt, id, i)
		}
		if (lo != nil && bytes.Compare(k, lo) < 0) || (hi != nil && bytes.Compare(k, hi) >= 0) {
			return fmt.Errorf("%w: chave da célula %d do nó %d fora dos limites do pai", ErrCorrupt, i, id)
		}
	}
	if n.leaf {
		return v.leaf(id, n, depth)
	}
	v.rep.Internals++
	for i := -1; i < len(n.cells); i++ {
		clo, chi := lo, hi
		if i >= 0 {
			clo = n.cells[i].key
		}
		if i+1 < len(n.cells) {
			chi = n.cells[i+1].key
		}
		if err := v.walk(n.child(i), clo, chi, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func (v *verifier) leaf(id pager.PageID, n *node, depth int) error {
	if v.rep.Depth == 0 {
		v.rep.Depth = depth
	}
	if depth != v.rep.Depth {
		return fmt.Errorf("%w: folha %d na profundidade %d, esperada %d", ErrCorrupt, id, depth, v.rep.Depth)
	}
	v.rep.Leaves++
	v.rep.Keys += len(n.cells)
	v.leaves = append(v.leaves, leafRef{id, n.link})
	for i := range n.cells {
		c := &n.cells[i]
		if c.word&overflowFlag == 0 {
			continue
		}
		var dup error
		_, err := v.t.readOverflow(pager.PageID(binary.LittleEndian.Uint32(c.val)), int(c.word&^overflowFlag),
			func(p pager.PageID) {
				v.rep.Overflows++
				if e := v.visit(p); e != nil && dup == nil {
					dup = e
				}
			})
		if err != nil {
			return err
		}
		if dup != nil {
			return dup
		}
	}
	return nil
}
