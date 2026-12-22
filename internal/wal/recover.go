package wal

import (
	"bufio"
	"fmt"
	"hash/crc32"
	"io"

	"minidb/internal/pager"
)

// Report resume o que a abertura do log encontrou.
type Report struct {
	Frames     int   // frames válidos
	TornBytes  int64 // bytes descartados a partir do primeiro frame inválido
	Suspicious bool  // havia frame válido depois do inválido (ver Open)
	Pages      int   // imagens de página reaplicadas
	Committed  int   // transações confirmadas reaplicadas (REDO)
	Aborted    int   // transações com ABORT explícito, ignoradas
	Discarded  int   // transações sem COMMIT, descartadas (UNDO)
}

// Handler recebe os efeitos da recuperação, nesta ordem: todas as RestorePage,
// uma PagesRestored, e então uma Redo por transação, em ordem de commit.
type Handler interface {
	RestorePage(img pager.Image) error
	PagesRestored() error
	Redo(commitTS uint64, writes []Write) error
}

// Open lê o log e descarta tudo a partir do primeiro frame inválido.
//
// Uma queda durante a escrita deixa naturalmente uma cauda inválida, e nada nela
// foi confirmado a um cliente. Se, porém, houver um frame válido logo depois do
// inválido, também é possível que a mídia tenha corrompido um frame já
// confirmado. Os dois casos são indistinguíveis, então o log segue o prefixo
// válido e sinaliza Report.Suspicious.
//
// discard, se não nulo, recebe a cauda suspeita antes de ela ser apagada.
func Open(f pager.File, discard func(io.Reader) error) (*Log, Report, error) {
	var rep Report
	l := &Log{f: f, epoch: 1, next: 1}
	size, err := f.Size()
	if err != nil {
		return nil, rep, err
	}
	var h [FileHeaderSize]byte
	if size >= FileHeaderSize {
		if _, err := f.ReadAt(h[:], 0); err != nil {
			return nil, rep, err
		}
	}
	if [8]byte(h[:8]) != magic || le.Uint32(h[28:]) != crc32.Checksum(h[:28], crcTable) {
		// O cabeçalho é sincronizado antes do primeiro frame. Se há só (parte
		// de) um cabeçalho, a queda foi durante a criação e nada se perdeu.
		if size > FileHeaderSize {
			return nil, rep, ErrHeader
		}
		return l, rep, l.reset()
	}
	if le.Uint32(h[8:]) != pager.PageSize {
		return nil, rep, fmt.Errorf("%w: tamanho de página %d", ErrHeader, le.Uint32(h[8:]))
	}
	l.epoch, l.next, l.off = le.Uint32(h[12:]), le.Uint64(h[16:]), size
	first := l.next

	end := int64(FileHeaderSize)
	bad, err := l.scan(first, func(_ record, n int64) error {
		rep.Frames++
		end += n
		return nil
	})
	if err != nil {
		return nil, rep, err
	}
	l.next = first + uint64(rep.Frames)
	rep.TornBytes = size - end
	if bad > 0 {
		at := end + bad
		_, _, ok, err := l.readFrame(io.NewSectionReader(f, at, size-at), size-at, l.next+1)
		if err != nil {
			return nil, rep, err
		}
		rep.Suspicious = ok
	}
	if rep.Suspicious && discard != nil {
		if err := discard(io.NewSectionReader(f, end, size-end)); err != nil {
			return nil, rep, err
		}
	}
	if rep.TornBytes > 0 {
		// Sem isto, um frame novo do mesmo tamanho poderia emendar em restos
		// antigos e ressuscitar escritas descartadas.
		if err := f.Truncate(end); err != nil {
			return nil, rep, err
		}
		if err := f.Sync(); err != nil {
			return nil, rep, err
		}
	}
	l.off = end
	return l, rep, nil
}

// scan entrega cada frame válido desde o início. bad é o tamanho declarado pelo
// frame inválido que encerrou a leitura, ou zero se não houve um plausível.
func (l *Log) scan(lsn uint64, fn func(r record, size int64) error) (bad int64, err error) {
	pos := int64(FileHeaderSize)
	r := bufio.NewReaderSize(io.NewSectionReader(l.f, pos, l.off-pos), 1<<16)
	for ; ; lsn++ {
		rec, n, ok, err := l.readFrame(r, l.off-pos, lsn)
		if err != nil {
			return 0, err
		}
		if !ok {
			return n, nil
		}
		if err := fn(rec, n); err != nil {
			return 0, err
		}
		pos += n
	}
}

// Recover reaplica o log sobre o arquivo de dados. É idempotente: repetir a
// operação, inclusive depois de uma queda no meio dela, leva ao mesmo estado.
//
//  1. Análise: localiza os checkpoints completos.
//  2. REDO físico: regrava as páginas desses checkpoints.
//  3. REDO lógico: reaplica as transações confirmadas depois do último deles.
//
// O UNDO é o descarte do que sobra: como o arquivo de dados e as páginas em
// cache jamais recebem dados não confirmados, não há o que reverter neles.
func (l *Log) Recover(rep *Report, h Handler) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	first := l.next - uint64(rep.Frames)

	// Uma queda no meio de um checkpoint deixa registros PAGE órfãos, e o
	// checkpoint feito pela recuperação seguinte reutiliza o mesmo número. Por
	// isso cada CHECKPOINT vale só para as últimas n imagens com o seu número.
	images, valid := map[uint64][]int{}, map[int]bool{}
	i, last := 0, -1
	_, err := l.scan(first, func(r record, _ int64) error {
		switch r.typ {
		case RecPage:
			images[r.txid] = append(images[r.txid], i)
		case RecCheckpoint:
			at := images[r.txid]
			if len(r.payload) != 4 || uint64(le.Uint32(r.payload)) > uint64(len(at)) {
				return fmt.Errorf("%w: checkpoint %d incompleto", ErrCorrupt, r.txid)
			}
			for _, j := range at[len(at)-int(le.Uint32(r.payload)):] {
				valid[j] = true
			}
			last = i
		}
		i++
		return nil
	})
	if err != nil {
		return err
	}

	i = -1
	_, err = l.scan(first, func(r record, _ int64) error {
		if i++; !valid[i] {
			return nil
		}
		if len(r.payload) != 4+pager.PageSize {
			return fmt.Errorf("%w: registro PAGE malformado", ErrCorrupt)
		}
		rep.Pages++
		return h.RestorePage(pager.Image{ID: pager.PageID(le.Uint32(r.payload)), Data: r.payload[4:]})
	})
	if err != nil {
		return err
	}
	if err := h.PagesRestored(); err != nil {
		return err
	}

	pending := map[uint64][]Write{}
	i = -1
	_, err = l.scan(first, func(r record, _ int64) error {
		if i++; i <= last {
			return nil // já refletido nas imagens do checkpoint
		}
		switch r.typ {
		case RecBegin:
			pending[r.txid] = nil
		case RecWrite:
			w, err := decodeWrite(r.payload)
			if err != nil {
				return err
			}
			pending[r.txid] = append(pending[r.txid], w)
		case RecAbort:
			delete(pending, r.txid)
			rep.Aborted++
		case RecCommit:
			ws := pending[r.txid]
			if len(r.payload) != 12 || int(le.Uint32(r.payload[8:])) != len(ws) {
				return fmt.Errorf("%w: COMMIT da transação %d não corresponde aos seus WRITEs", ErrCorrupt, r.txid)
			}
			delete(pending, r.txid)
			rep.Committed++
			return h.Redo(le.Uint64(r.payload), ws)
		}
		return nil
	})
	rep.Discarded = len(pending)
	return err
}
