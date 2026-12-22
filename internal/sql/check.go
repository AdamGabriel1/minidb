package sql

import "fmt"

// CheckTable confere que cada linha está sob a própria chave primária e que cada
// índice contém exatamente uma entrada por linha, com o valor atual.
func CheckTable(t *Table, st Storage) error {
	rows := 0
	it := st.Scan(t.Space, nil, nil)
	for it.Next() {
		row, err := decodeRow(it.Value(), len(t.Columns))
		if err != nil {
			return err
		}
		if string(t.rowKey(row)) != string(it.Key()) {
			return fmt.Errorf("%w: linha de %q sob a chave errada", errRow, t.Name)
		}
		for _, ix := range t.Indexes {
			if _, ok, err := st.Get(ix.Space, t.indexKey(ix, row)); err != nil {
				return err
			} else if !ok {
				return fmt.Errorf("%w: falta entrada no índice %q", errRow, ix.Name)
			}
		}
		rows++
	}
	if err := it.Err(); err != nil {
		return err
	}
	// Toda linha tem sua entrada; com contagens iguais, não há entrada sobrando.
	for _, ix := range t.Indexes {
		n := 0
		it := st.Scan(ix.Space, nil, nil)
		for it.Next() {
			n++
		}
		if err := it.Err(); err != nil {
			return err
		}
		if n != rows {
			return fmt.Errorf("%w: índice %q com %d entradas para %d linhas", errRow, ix.Name, n, rows)
		}
	}
	return nil
}
