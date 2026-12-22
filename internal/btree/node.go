package btree

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"sort"

	"minidb/internal/pager"
)

// Página de nó, depois do cabeçalho comum de 24 bytes:
//
//	24 u16 número de células
//	26 u16 reservado
//	28 u32 link: próxima folha (folha) ou filho mais à esquerda (interno)
//	32 u16 × n  slots com o deslocamento de cada célula, em ordem de chave
//	…  espaço livre …
//	   células, empacotadas do fim da página para o começo
//
// Célula de folha:   u16 klen | u32 vlen (bit 31 = overflow) | chave | valor ou u32 página
// Célula de interno: u16 klen | u32 filho                    | chave
//
// Em um nó interno, a célula i diz que o filho i contém chaves >= chave i.
const (
	offCount  = pager.HeaderSize
	offLink   = offCount + 4
	offSlots  = offLink + 4
	usable    = pager.PageSize - offSlots
	cellFixed = 6
	slotSize  = 2

	// MaxKey e maxLeafCell garantem ao menos quatro células por página. É isso
	// que faz toda divisão por bytes produzir duas metades acima de minFill.
	MaxKey      = 768
	maxLeafCell = 1008
	minFill     = usable / 4

	overflowFlag = 1 << 31
	// MaxValue limita um valor individual; os maiores que cabem numa célula vão
	// para uma cadeia de páginas de overflow.
	MaxValue = 16 << 20
)

type cell struct {
	key  []byte
	val  []byte // folha: conteúdo embutido, ou os 4 bytes da página de overflow
	word uint32 // folha: vlen com overflowFlag; interno: filho
}

func (c *cell) size() int { return cellFixed + len(c.key) + len(c.val) + slotSize }

func (c *cell) child() pager.PageID { return pager.PageID(c.word) }

// node é a forma decodificada usada pelas escritas. Leituras buscam direto nos
// bytes da página.
type node struct {
	leaf  bool
	link  pager.PageID
	cells []cell
}

func cellsSize(cs []cell) int {
	n := 0
	for i := range cs {
		n += cs[i].size()
	}
	return n
}

func innerCell(key []byte, child pager.PageID) cell {
	return cell{key: key, word: uint32(child)}
}

func (n *node) child(i int) pager.PageID {
	if i < 0 {
		return n.link
	}
	return n.cells[i].child()
}

func (n *node) insert(i int, c cell) {
	n.cells = append(n.cells, cell{})
	copy(n.cells[i+1:], n.cells[i:])
	n.cells[i] = c
}

func (n *node) remove(i int) { n.cells = append(n.cells[:i], n.cells[i+1:]...) }

// ---- acesso direto aos bytes ----

func pageCount(b []byte) int         { return int(binary.LittleEndian.Uint16(b[offCount:])) }
func pageLink(b []byte) pager.PageID { return pager.PageID(binary.LittleEndian.Uint32(b[offLink:])) }

func rawCell(b []byte, i int) (word uint32, key, rest []byte) {
	off := binary.LittleEndian.Uint16(b[offSlots+slotSize*i:])
	c := b[off:]
	klen := binary.LittleEndian.Uint16(c)
	return binary.LittleEndian.Uint32(c[2:]), c[cellFixed : cellFixed+int(klen)], c[cellFixed+int(klen):]
}

// lowerBound devolve o primeiro índice com chave >= key.
func lowerBound(b, key []byte) (int, bool) {
	n := pageCount(b)
	i := sort.Search(n, func(i int) bool {
		_, k, _ := rawCell(b, i)
		return bytes.Compare(k, key) >= 0
	})
	if i < n {
		_, k, _ := rawCell(b, i)
		return i, bytes.Equal(k, key)
	}
	return i, false
}

// childFor devolve o índice do filho que cobre key; -1 é o filho em link.
func childFor(b, key []byte) int {
	i, eq := lowerBound(b, key)
	if eq {
		return i
	}
	return i - 1
}

func childAt(b []byte, i int) pager.PageID {
	if i < 0 {
		return pageLink(b)
	}
	w, _, _ := rawCell(b, i)
	return pager.PageID(w)
}

// decode copia a página uma vez; as células são fatias dessa cópia.
func decode(p *pager.Page) (*node, error) {
	n := &node{leaf: p.Type() == pager.TypeLeaf}
	if !n.leaf && p.Type() != pager.TypeInternal {
		return nil, fmt.Errorf("%w: página %d tem tipo %d, esperado nó", ErrCorrupt, p.ID, p.Type())
	}
	b := append([]byte(nil), p.Data...)
	n.link = pageLink(b)
	cnt := pageCount(b)
	if offSlots+cnt*slotSize > len(b) {
		return nil, fmt.Errorf("%w: página %d com %d células", ErrCorrupt, p.ID, cnt)
	}
	n.cells = make([]cell, cnt, cnt+1)
	for i := range n.cells {
		off := int(binary.LittleEndian.Uint16(b[offSlots+slotSize*i:]))
		if off < offSlots || off+cellFixed > len(b) {
			return nil, fmt.Errorf("%w: slot %d da página %d", ErrCorrupt, i, p.ID)
		}
		klen := int(binary.LittleEndian.Uint16(b[off:]))
		word := binary.LittleEndian.Uint32(b[off+2:])
		vlen := 0
		if n.leaf {
			vlen = int(word)
			if word&overflowFlag != 0 {
				vlen = 4
			}
		}
		k := off + cellFixed
		if k+klen+vlen > len(b) {
			return nil, fmt.Errorf("%w: célula %d da página %d", ErrCorrupt, i, p.ID)
		}
		n.cells[i] = cell{
			key: b[k : k+klen : k+klen], val: b[k+klen : k+klen+vlen : k+klen+vlen],
			word: word,
		}
	}
	return n, nil
}

func encode(n *node, p *pager.Page) {
	b := p.Data
	clear(b[pager.HeaderSize:])
	if n.leaf {
		p.SetType(pager.TypeLeaf)
	} else {
		p.SetType(pager.TypeInternal)
	}
	binary.LittleEndian.PutUint16(b[offCount:], uint16(len(n.cells)))
	binary.LittleEndian.PutUint32(b[offLink:], uint32(n.link))
	off := pager.PageSize
	for i := range n.cells {
		c := &n.cells[i]
		off -= c.size() - slotSize
		binary.LittleEndian.PutUint16(b[offSlots+slotSize*i:], uint16(off))
		binary.LittleEndian.PutUint16(b[off:], uint16(len(c.key)))
		binary.LittleEndian.PutUint32(b[off+2:], c.word)
		copy(b[off+cellFixed:], c.key)
		copy(b[off+cellFixed+len(c.key):], c.val)
	}
}

// splitPoint escolhe onde dividir cells para equilibrar os bytes. Em folhas,
// [0:i) fica à esquerda e [i:] à direita. Em internos, a célula i sobe para o
// pai e não conta em nenhum lado.
func splitPoint(cells []cell, leaf bool) int {
	total, left := cellsSize(cells), 0
	best, bestDiff := -1, 0
	for i := 1; i < len(cells); i++ {
		left += cells[i-1].size()
		right := total - left
		if !leaf {
			if i == len(cells)-1 {
				break
			}
			right -= cells[i].size()
		}
		diff := left - right
		if diff < 0 {
			diff = -diff
		}
		if best < 0 || diff < bestDiff {
			best, bestDiff = i, diff
		}
	}
	return best
}

// shortestSeparator devolve o menor prefixo de b estritamente maior que a.
// Exige a < b. Separadores curtos aumentam o fan-out dos nós internos.
func shortestSeparator(a, b []byte) []byte {
	i := 0
	for i < len(a) && a[i] == b[i] {
		i++
	}
	return b[:i+1]
}
