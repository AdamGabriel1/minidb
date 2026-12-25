package mvcc

import (
	"minidb/internal/btree"
	"minidb/internal/wal"
)

// Version é uma versão confirmada de uma chave.
type Version struct {
	Key  []byte
	TS   uint64
	Live bool // falso: a chave foi apagada neste commit
	Data []byte
}

// LastTS é o timestamp do último commit.
func (m *Manager) LastTS() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastTS
}

// Nodes devolve os nós da árvore de um espaço (ver btree.Tree.Nodes).
func (m *Manager) Nodes(space uint32, limit int) ([]btree.NodeInfo, bool, error) {
	t, err := m.st.tree(space, false)
	if err != nil || t == nil {
		return nil, false, err
	}
	return t.Nodes(limit)
}

// Versions lista versões na ordem da árvore: por chave, da mais nova à mais velha.
func (m *Manager) Versions(space uint32, limit int) (out []Version, more bool, err error) {
	t, err := m.st.tree(space, false)
	if err != nil || t == nil {
		return nil, false, err
	}
	c := t.RangeScan(nil, nil)
	for c.Next() {
		if len(out) == limit {
			return out, true, nil
		}
		k, ts, err := SplitKey(c.Key())
		if err != nil {
			return nil, false, err
		}
		data, live, err := decodeVersion(c.Value())
		if err != nil {
			return nil, false, err
		}
		out = append(out, Version{Key: k, TS: ts, Live: live, Data: append([]byte(nil), data...)})
	}
	return out, false, c.Err()
}

// SplitKey separa a chave original e o timestamp de uma chave de folha.
func SplitKey(vk []byte) (key []byte, ts uint64, err error) {
	esc, ts, err := splitVersion(vk)
	if err != nil {
		return nil, 0, err
	}
	return unescapeKey(esc), ts, nil
}

// SeparatorKey recupera o que houver da chave original em um separador de nó
// interno, que pode estar cortado em qualquer ponto.
func SeparatorKey(b []byte) []byte {
	var out []byte
	for i := 0; i < len(b); i++ {
		if b[i] == 0 {
			if i+1 < len(b) && b[i+1] == 0 {
				break // terminador: o resto é timestamp
			}
			i++ // pula o FF do escape
			out = append(out, 0)
			continue
		}
		out = append(out, b[i])
	}
	return out
}

// Frames devolve os últimos registros do WAL.
func (m *Manager) Frames(limit int) ([]wal.Frame, int, error) { return m.log.Frames(limit) }
