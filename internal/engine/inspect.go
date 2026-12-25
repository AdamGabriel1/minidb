package engine

import (
	"fmt"
	"strings"

	"minidb/internal/btree"
	"minidb/internal/mvcc"
	"minidb/internal/sql"
	"minidb/internal/wal"
)

// Space é uma árvore do banco: o catálogo, uma tabela ou um índice.
type Space struct {
	ID    uint32
	Name  string
	Kind  string // "catálogo", "tabela" ou "índice"
	Table *sql.Table
	types []sql.Type
}

// Key mostra uma chave do espaço em forma legível.
func (s Space) Key(b []byte) string {
	if s.Table == nil {
		return string(b)
	}
	return sql.DescribeKey(b, s.types...)
}

// Row mostra o conteúdo gravado sob uma chave do espaço.
func (s Space) Row(b []byte) string {
	if s.Kind != "tabela" {
		return ""
	}
	row, err := s.Table.DecodeRow(b)
	if err != nil {
		return "linha ilegível"
	}
	parts := make([]string, len(row))
	for i, v := range row {
		parts[i] = fmt.Sprintf("%s=%s", s.Table.Columns[i].Name, v)
	}
	return strings.Join(parts, ", ")
}

// Inspection é uma fotografia das estruturas internas. Só o espaço pedido vem
// com nós e versões.
type Inspection struct {
	Spaces       []Space
	Selected     int // posição em Spaces
	Nodes        []btree.NodeInfo
	MoreNodes    bool
	Versions     []mvcc.Version
	MoreVersions bool
	Frames       []wal.Frame
	FrameTotal   int
	WALBytes     int64
	LastTS       uint64
}

// Inspect fotografa o banco. Um espaço inexistente equivale ao primeiro.
func (db *DB) Inspect(space uint32, maxNodes, maxVersions, maxFrames int) (*Inspection, error) {
	tables, err := db.Tables()
	if err != nil {
		return nil, err
	}
	leave, err := db.enter()
	if err != nil {
		return nil, err
	}
	defer leave()
	in := &Inspection{LastTS: db.mgr.LastTS()}
	for _, t := range tables {
		pk := t.Columns[t.PK].Type
		in.Spaces = append(in.Spaces, Space{ID: t.Space, Name: t.Name, Kind: "tabela", Table: t, types: []sql.Type{pk}})
		for _, ix := range t.Indexes {
			in.Spaces = append(in.Spaces, Space{ID: ix.Space, Name: ix.Name, Kind: "índice", Table: t,
				types: []sql.Type{t.Columns[ix.Column].Type, pk}})
		}
	}
	in.Spaces = append(in.Spaces, Space{ID: catalogSpace, Name: "catálogo", Kind: "catálogo"})
	for i, s := range in.Spaces {
		if s.ID == space {
			in.Selected = i
		}
	}
	id := in.Spaces[in.Selected].ID
	if in.Nodes, in.MoreNodes, err = db.mgr.Nodes(id, maxNodes); err != nil {
		return nil, err
	}
	if in.Versions, in.MoreVersions, err = db.mgr.Versions(id, maxVersions); err != nil {
		return nil, err
	}
	if in.Frames, in.FrameTotal, err = db.mgr.Frames(maxFrames); err != nil {
		return nil, err
	}
	in.WALBytes = db.log.Size()
	return in, nil
}

// Snapshot devolve a transação aberta da sessão e o commit que ela enxerga.
func (s *Session) Snapshot() (tx, ts uint64, open bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tx == nil {
		return 0, 0, false
	}
	return s.tx.ID(), s.tx.Snapshot(), true
}
