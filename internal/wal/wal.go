// Package wal implementa o Write-Ahead Log.
//
// O log guarda dois tipos de informação:
//
//   - lógica: BEGIN, WRITE, COMMIT e ABORT de cada transação. Um commit só é
//     confirmado ao cliente depois do fsync do seu registro COMMIT;
//   - física: PAGE e CHECKPOINT, as imagens completas das páginas que um
//     checkpoint vai gravar no arquivo de dados. Elas ficam duráveis aqui antes
//     de tocar o destino, o que torna inofensiva uma página gravada pela metade.
package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"sync"

	"minidb/internal/pager"
)

type RecordType uint8

const (
	RecBegin RecordType = iota + 1
	RecWrite
	RecCommit
	RecAbort
	RecPage
	RecCheckpoint
)

func (t RecordType) String() string {
	names := [...]string{"?", "BEGIN", "WRITE", "COMMIT", "ABORT", "PAGE", "CHECKPOINT"}
	if int(t) < len(names) {
		return names[t]
	}
	return names[0]
}

// Cabeçalho do arquivo (32 bytes, little-endian):
//
//	0 "MDBWAL\x00\x01" | 8 u32 página | 12 u32 época | 16 u64 LSN inicial | 24 u32 zero | 28 u32 CRC32-C de [0:28]
//
// Cabeçalho do frame (32 bytes), seguido do payload:
//
//	0 u32 CRC32-C de [4:32] + payload | 4 u32 tamanho do payload | 8 u64 LSN
//	16 u64 transação (ou número do checkpoint) | 24 u8 tipo | 25..27 zero | 28 u32 época
//
// A época muda a cada truncamento, então restos de um log anterior nunca são
// aceitos como frames válidos.
const (
	FileHeaderSize  = 32
	FrameHeaderSize = 32
	maxPayload      = 64 << 20
	flushThreshold  = 64 << 10
)

var (
	ErrHeader  = errors.New("wal: cabeçalho do log corrompido")
	ErrCorrupt = errors.New("wal: conteúdo do log inconsistente")
	magic      = [8]byte{'M', 'D', 'B', 'W', 'A', 'L', 0, 1}
	crcTable   = crc32.MakeTable(crc32.Castagnoli)
	le         = binary.LittleEndian
)

// Write é uma mutação lógica: grava ou apaga uma chave de um espaço (tabela ou
// índice).
type Write struct {
	Space  uint32
	Key    []byte
	Value  []byte
	Delete bool
}

// Log é seguro para uso concorrente. Uma falha de E/S é definitiva: depois de um
// fsync que falhou não há como saber o que chegou ao disco, então todas as
// operações seguintes devolvem o mesmo erro até o banco ser reaberto.
type Log struct {
	mu     sync.Mutex
	f      pager.File
	epoch  uint32
	next   uint64 // próximo LSN
	off    int64  // fim dos bytes já entregues ao arquivo
	buf    []byte // frames ainda não entregues
	failed error
}

func (l *Log) fail(err error) error {
	if err != nil && l.failed == nil {
		l.failed = fmt.Errorf("wal: falha de E/S, reabra o banco: %w", err)
	}
	return l.failed
}

func (l *Log) append(t RecordType, txid uint64, parts ...[]byte) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failed != nil {
		return l.failed
	}
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	if n > maxPayload {
		return fmt.Errorf("wal: registro de %d bytes excede o limite", n)
	}
	start := len(l.buf)
	l.buf = append(l.buf, make([]byte, FrameHeaderSize)...)
	for _, p := range parts {
		l.buf = append(l.buf, p...)
	}
	h := l.buf[start:]
	le.PutUint32(h[4:], uint32(n))
	le.PutUint64(h[8:], l.next)
	le.PutUint64(h[16:], txid)
	h[24] = byte(t)
	le.PutUint32(h[28:], l.epoch)
	le.PutUint32(h, crc32.Checksum(h[4:], crcTable))
	l.next++
	if len(l.buf) >= flushThreshold {
		return l.flush()
	}
	return nil
}

func (l *Log) flush() error {
	if l.failed != nil || len(l.buf) == 0 {
		return l.failed
	}
	if _, err := l.f.WriteAt(l.buf, l.off); err != nil {
		return l.fail(err)
	}
	l.off += int64(len(l.buf))
	if l.buf = l.buf[:0]; cap(l.buf) > 4*flushThreshold {
		l.buf = nil
	}
	return nil
}

// Flush entrega os frames ao sistema operacional, sem garantir durabilidade.
func (l *Log) Flush() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.flush()
}

// Sync torna duráveis todos os registros já anexados.
func (l *Log) Sync() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.flush(); err != nil {
		return err
	}
	return l.fail(l.f.Sync())
}

func (l *Log) Begin(txid uint64) error { return l.append(RecBegin, txid) }
func (l *Log) Abort(txid uint64) error { return l.append(RecAbort, txid) }

// Write registra uma mutação: u32 espaço | u8 apagar | u32 klen | chave | valor.
func (l *Log) Write(txid uint64, w Write) error {
	var h [9]byte
	le.PutUint32(h[:], w.Space)
	if w.Delete {
		h[4] = 1
	}
	le.PutUint32(h[5:], uint32(len(w.Key)))
	return l.append(RecWrite, txid, h[:], w.Key, w.Value)
}

func decodeWrite(b []byte) (Write, error) {
	if len(b) < 9 || uint64(le.Uint32(b[5:])) > uint64(len(b)-9) {
		return Write{}, fmt.Errorf("%w: registro WRITE malformado", ErrCorrupt)
	}
	k := 9 + int(le.Uint32(b[5:]))
	return Write{Space: le.Uint32(b), Delete: b[4] == 1, Key: b[9:k:k], Value: b[k:]}, nil
}

// Commit registra o timestamp e quantos WRITEs a transação tem no log. Só vale
// como confirmação depois de Sync.
func (l *Log) Commit(txid, ts uint64, writes int) error {
	var b [12]byte
	le.PutUint64(b[:], ts)
	le.PutUint32(b[8:], uint32(writes))
	return l.append(RecCommit, txid, b[:])
}

// Checkpoint registra as imagens de página e as torna duráveis. Só depois disso
// elas podem ser gravadas no arquivo de dados.
func (l *Log) Checkpoint(seq uint64, imgs []pager.Image) error {
	for _, img := range imgs {
		var h [4]byte
		le.PutUint32(h[:], uint32(img.ID))
		if err := l.append(RecPage, seq, h[:], img.Data); err != nil {
			return err
		}
	}
	var n [4]byte
	le.PutUint32(n[:], uint32(len(imgs)))
	if err := l.append(RecCheckpoint, seq, n[:]); err != nil {
		return err
	}
	return l.Sync()
}

// Truncate esvazia o log e inicia uma nova época. Só é seguro quando tudo que o
// log contém já está durável no arquivo de dados.
func (l *Log) Truncate() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.failed != nil {
		return l.failed
	}
	l.buf = l.buf[:0]
	l.epoch++
	return l.fail(l.reset())
}

// reset: uma queda em qualquer ponto deixa ou o log antigo (cuja repetição é
// idempotente), ou um log vazio, ou um cabeçalho novo sem frames da nova época.
func (l *Log) reset() error {
	if err := l.f.Truncate(0); err != nil {
		return err
	}
	var h [FileHeaderSize]byte
	copy(h[:], magic[:])
	le.PutUint32(h[8:], pager.PageSize)
	le.PutUint32(h[12:], l.epoch)
	le.PutUint64(h[16:], l.next)
	le.PutUint32(h[28:], crc32.Checksum(h[:28], crcTable))
	if _, err := l.f.WriteAt(h[:], 0); err != nil {
		return err
	}
	l.off = FileHeaderSize
	return l.f.Sync()
}

// Size é o tamanho lógico do log, incluindo o que ainda está em memória.
func (l *Log) Size() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.off + int64(len(l.buf))
}

func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return errors.Join(l.flush(), l.f.Close())
}

// readFrame lê e valida um frame com o LSN esperado. ok falso significa frame
// ausente, incompleto ou corrompido; err é reservado a falhas de E/S. size vale
// mesmo com ok falso, quando o cabeçalho ao menos parece plausível.
func (l *Log) readFrame(r io.Reader, remaining int64, lsn uint64) (rec record, size int64, ok bool, err error) {
	if remaining < FrameHeaderSize {
		return rec, 0, false, nil
	}
	var h [FrameHeaderSize]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return rec, 0, false, err
	}
	n := int64(le.Uint32(h[4:]))
	if n > maxPayload || n > remaining-FrameHeaderSize {
		return rec, 0, false, nil
	}
	size = FrameHeaderSize + n
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return rec, 0, false, err
	}
	sum := crc32.Update(crc32.Checksum(h[4:], crcTable), crcTable, b)
	if sum != le.Uint32(h[:]) || le.Uint64(h[8:]) != lsn || le.Uint32(h[28:]) != l.epoch {
		return rec, size, false, nil
	}
	return record{RecordType(h[24]), le.Uint64(h[16:]), b}, size, true, nil
}

type record struct {
	typ     RecordType
	txid    uint64
	payload []byte
}
