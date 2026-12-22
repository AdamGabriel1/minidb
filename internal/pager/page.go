// Package pager administra o arquivo de dados como um vetor de páginas de 4 KB:
// alocação, free list, cache LRU com pin/unpin e controle de páginas sujas.
//
// Política no-steal: uma página suja nunca vai para o arquivo de dados por causa
// do cache. Ela só é escrita por um checkpoint, depois que sua imagem completa
// já está durável no WAL. Assim o arquivo em disco sempre corresponde a um
// checkpoint, e a recuperação nunca precisa desfazer nada nele.
package pager

import (
	"container/list"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
)

const (
	PageSize      = 4096
	HeaderSize    = 24
	FormatVersion = 1
)

// PageID é a posição da página no arquivo. Zero é a página meta e, por isso,
// também serve de "ponteiro nulo" em todas as estruturas.
type PageID uint32

type PageType uint8

const (
	TypeMeta PageType = iota + 1
	TypeFree
	TypeLeaf
	TypeInternal
	TypeOverflow
)

var (
	ErrChecksum = errors.New("pager: checksum de página inválido")
	ErrCorrupt  = errors.New("pager: página corrompida")
	ErrNotADB   = errors.New("pager: o arquivo não é um banco minidb")
)

var crcTable = crc32.MakeTable(crc32.Castagnoli)

// Page é um quadro do cache. Data só pode ser acessado enquanto a página está
// fixada, e só pode ser alterado por quem detém o latch de escrita da estrutura
// dona da página.
type Page struct {
	ID   PageID
	Data []byte

	// Protegidos por Pager.mu.
	pins  int
	dirty bool
	elem  *list.Element // não nulo somente quando a página pode ser despejada
}

func (p *Page) Type() PageType     { return PageType(p.Data[5]) }
func (p *Page) SetType(t PageType) { p.Data[5] = byte(t) }

// Cabeçalho comum (little-endian):
//
//	0  u32 CRC32-C de [4:4096]
//	4  u8  versão do formato
//	5  u8  tipo
//	6  u16 reservado (zero)
//	8  u32 id da própria página (detecta escrita no lugar errado)
//	12 u32 reservado (zero)
//	16 u64 número do checkpoint que gravou a página
func initHeader(b []byte, id PageID, t PageType) {
	b[4] = FormatVersion
	b[5] = byte(t)
	binary.LittleEndian.PutUint32(b[8:], uint32(id))
}

func seal(b []byte, seq uint64) {
	binary.LittleEndian.PutUint64(b[16:], seq)
	binary.LittleEndian.PutUint32(b, crc32.Checksum(b[4:PageSize], crcTable))
}

// Validate confere checksum, versão e identidade de uma imagem de página.
func Validate(id PageID, b []byte) error {
	if len(b) != PageSize {
		return fmt.Errorf("%w: página %d com %d bytes", ErrCorrupt, id, len(b))
	}
	if binary.LittleEndian.Uint32(b) != crc32.Checksum(b[4:], crcTable) {
		return fmt.Errorf("%w (página %d)", ErrChecksum, id)
	}
	if b[4] != FormatVersion {
		return fmt.Errorf("%w: versão de formato %d não suportada", ErrCorrupt, b[4])
	}
	if got := binary.LittleEndian.Uint32(b[8:]); got != uint32(id) {
		return fmt.Errorf("%w: posição %d contém a página %d", ErrCorrupt, id, got)
	}
	return nil
}

// Meta é o conteúdo da página 0.
type Meta struct {
	PageCount     uint32
	FreeHead      PageID
	FreeCount     uint32
	DirRoot       PageID // raiz da árvore-diretório (espaço → raiz)
	CheckpointSeq uint64
	LastCommitTS  uint64
	NextTxID      uint64
}

var magic = [8]byte{'M', 'I', 'N', 'I', 'D', 'B', 0, 1}

func (m *Meta) encode() []byte {
	b := make([]byte, PageSize)
	initHeader(b, 0, TypeMeta)
	copy(b[24:], magic[:])
	le := binary.LittleEndian
	le.PutUint32(b[32:], PageSize)
	le.PutUint32(b[36:], m.PageCount)
	le.PutUint32(b[40:], uint32(m.FreeHead))
	le.PutUint32(b[44:], m.FreeCount)
	le.PutUint32(b[48:], uint32(m.DirRoot))
	le.PutUint64(b[56:], m.CheckpointSeq)
	le.PutUint64(b[64:], m.LastCommitTS)
	le.PutUint64(b[72:], m.NextTxID)
	seal(b, m.CheckpointSeq)
	return b
}

func decodeMeta(b []byte) (Meta, error) {
	if [8]byte(b[24:32]) != magic {
		return Meta{}, ErrNotADB
	}
	if err := Validate(0, b); err != nil {
		return Meta{}, err
	}
	le := binary.LittleEndian
	if ps := le.Uint32(b[32:]); ps != PageSize {
		return Meta{}, fmt.Errorf("%w: tamanho de página %d", ErrCorrupt, ps)
	}
	return Meta{
		PageCount:     le.Uint32(b[36:]),
		FreeHead:      PageID(le.Uint32(b[40:])),
		FreeCount:     le.Uint32(b[44:]),
		DirRoot:       PageID(le.Uint32(b[48:])),
		CheckpointSeq: le.Uint64(b[56:]),
		LastCommitTS:  le.Uint64(b[64:]),
		NextTxID:      le.Uint64(b[72:]),
	}, nil
}
