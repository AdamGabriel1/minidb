package btree

import "minidb/internal/pager"

// NodeInfo descreve um nó para inspeção. Em um nó interno, Children tem um
// elemento a mais que Keys.
type NodeInfo struct {
	ID       pager.PageID
	Next     pager.PageID // folhas: próxima folha
	Leaf     bool
	Depth    int
	Used     int // bytes ocupados, de Capacity
	Keys     [][]byte
	Children []pager.PageID
}

// Capacity é quantos bytes de células cabem em um nó.
const Capacity = usable

// Nodes devolve até limit nós, nível por nível a partir da raiz. more informa
// se a árvore tem outros.
func (t *Tree) Nodes(limit int) (out []NodeInfo, more bool, err error) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	type item struct {
		id    pager.PageID
		depth int
	}
	queue := []item{{t.root, 1}}
	for len(queue) > 0 {
		if len(out) == limit {
			return out, true, nil
		}
		it := queue[0]
		queue = queue[1:]
		n, err := t.read(it.id)
		if err != nil {
			return nil, false, err
		}
		info := NodeInfo{ID: it.id, Leaf: n.leaf, Depth: it.depth, Used: cellsSize(n.cells)}
		for i := range n.cells {
			info.Keys = append(info.Keys, n.cells[i].key)
		}
		if n.leaf {
			info.Next = n.link
		} else {
			for i := -1; i < len(n.cells); i++ {
				info.Children = append(info.Children, n.child(i))
				queue = append(queue, item{n.child(i), it.depth + 1})
			}
		}
		out = append(out, info)
	}
	return out, false, nil
}
