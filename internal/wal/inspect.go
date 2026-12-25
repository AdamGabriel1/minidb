package wal

// Frame descreve um registro do log para inspeção.
type Frame struct {
	LSN   uint64
	Tx    uint64
	Type  RecordType
	Size  int64
	Write *Write // só em WRITE
	TS    uint64 // só em COMMIT
}

// Frames devolve os últimos limit registros e o total existente no log.
func (l *Log) Frames(limit int) (out []Frame, total int, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.flush(); err != nil {
		return nil, 0, err
	}
	var h [FileHeaderSize]byte
	if _, err := l.f.ReadAt(h[:], 0); err != nil {
		return nil, 0, err
	}
	lsn := le.Uint64(h[16:])
	_, err = l.scan(lsn, func(r record, size int64) error {
		f := Frame{LSN: lsn, Tx: r.txid, Type: r.typ, Size: size}
		switch r.typ {
		case RecWrite:
			w, err := decodeWrite(r.payload)
			if err != nil {
				return err
			}
			f.Write = &w
		case RecCommit:
			if len(r.payload) != 12 {
				return ErrCorrupt
			}
			f.TS = le.Uint64(r.payload)
		}
		lsn++
		total++
		if out = append(out, f); len(out) > limit {
			out = out[1:]
		}
		return nil
	})
	return out, total, err
}
