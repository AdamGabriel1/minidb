package btree

import "bytes"

type entry struct{ key, val []byte }

// Cursor percorre [start, end) em ordem crescente. Ele copia uma folha por vez
// sob o latch e o solta entre folhas, reposicionando-se pela última chave lida.
// Por isso uma varredura longa não bloqueia escritores, e divisões ou fusões no
// meio do caminho não o invalidam.
type Cursor struct {
	t         *Tree
	next, end []byte
	buf       []entry
	pos       int
	done      bool
	err       error
}

// RangeScan abre um cursor. start nil começa na primeira chave; end nil vai até
// a última.
func (t *Tree) RangeScan(start, end []byte) *Cursor {
	return &Cursor{t: t, next: bytes.Clone(start), end: bytes.Clone(end), pos: -1}
}

// Next avança e informa se há entrada. Ao receber false, confira Err.
func (c *Cursor) Next() bool {
	c.pos++
	if c.pos < len(c.buf) {
		return true
	}
	if c.done || c.err != nil {
		return false
	}
	c.buf, c.pos = c.buf[:0], 0
	if c.err = c.fill(); c.err != nil {
		c.buf = nil
	}
	return len(c.buf) > 0
}

func (c *Cursor) Key() []byte   { return c.buf[c.pos].key }
func (c *Cursor) Value() []byte { return c.buf[c.pos].val }
func (c *Cursor) Err() error    { return c.err }

func (c *Cursor) fill() error {
	t := c.t
	t.mu.RLock()
	defer t.mu.RUnlock()
	p, err := t.descend(c.next)
	if err != nil {
		return err
	}
	i, _ := lowerBound(p.Data, c.next)
	for {
		for ; i < pageCount(p.Data); i++ {
			_, k, _ := rawCell(p.Data, i)
			if c.end != nil && bytes.Compare(k, c.end) >= 0 {
				c.done = true
				break
			}
			v, err := t.valueAt(p.Data, i)
			if err != nil {
				t.pg.Unpin(p, false)
				return err
			}
			c.buf = append(c.buf, entry{bytes.Clone(k), v})
		}
		next := pageLink(p.Data)
		t.pg.Unpin(p, false)
		c.done = c.done || next == 0
		if c.done || len(c.buf) > 0 {
			break
		}
		if p, err = t.pg.Get(next); err != nil {
			return err
		}
		i = 0
	}
	if n := len(c.buf); n > 0 {
		last := c.buf[n-1].key
		c.next = append(append(make([]byte, 0, len(last)+1), last...), 0) // sucessor imediato
	}
	return nil
}
