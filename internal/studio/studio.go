// Package studio expõe o banco e suas estruturas internas à interface web, que
// é a mesma no navegador (WebAssembly) e em "minidb studio" (HTTP local).
package studio

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"minidb/internal/btree"
	"minidb/internal/engine"
	"minidb/internal/mvcc"
	"minidb/internal/pager"
)

const (
	maxRows     = 500
	maxNodes    = 200
	maxVersions = 300
	maxFrames   = 200
)

type object = map[string]any

// Studio mantém duas sessões, A e B, para mostrar o isolamento entre elas.
type Studio struct {
	mu       sync.Mutex
	db       *engine.DB
	mem      memFS // nil quando o banco está em disco
	sessions map[string]*engine.Session
}

// New usa um banco já aberto. Quem o abriu continua responsável por fechá-lo.
func New(db *engine.DB) *Studio {
	s := &Studio{}
	s.attach(db)
	return s
}

// NewMemory cria um banco vazio na memória.
func NewMemory() (*Studio, error) {
	s := &Studio{}
	return s, s.openMemory(memFS{})
}

func (s *Studio) openMemory(files memFS) error {
	db, err := engine.Open("db", engine.Options{FS: files})
	if err != nil {
		return err
	}
	s.mem = files
	s.attach(db)
	return nil
}

func (s *Studio) attach(db *engine.DB) {
	s.db = db
	s.sessions = map[string]*engine.Session{"A": db.Session(), "B": db.Session()}
}

// Close desfaz as transações abertas nas sessões.
func (s *Studio) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, x := range s.sessions {
		x.Close()
	}
}

type request struct {
	Sessao string `json:"sessao"`
	SQL    string `json:"sql"`
	Espaco uint32 `json:"espaco"`
}

// Call executa uma operação da interface. A resposta é sempre JSON, e um erro
// vira {"erro": "..."}.
func (s *Studio) Call(name string, body []byte) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	var req request
	var out object
	err := json.Unmarshal(body, &req)
	if err == nil {
		out, err = s.call(name, req)
	}
	if out == nil {
		out = object{}
	}
	if err != nil {
		out["erro"] = err.Error()
	}
	b, err := json.Marshal(out)
	if err != nil {
		return []byte(`{"erro":"resposta inválida"}`)
	}
	return b
}

func (s *Studio) call(name string, req request) (object, error) {
	switch name {
	case "exec":
		return s.exec(req)
	case "estado":
		return s.state(req.Espaco)
	case "checkpoint":
		return object{"mensagem": "Checkpoint: páginas gravadas no arquivo de dados e WAL esvaziado."}, s.db.Checkpoint()
	case "vacuum":
		n, err := s.db.Vacuum()
		return object{"mensagem": fmt.Sprintf("Vacuum: %d versões antigas removidas.", n)}, err
	case "verificar":
		reps, err := s.db.Verify()
		return object{"mensagem": fmt.Sprintf("Íntegro: %d árvores conferidas.", len(reps))}, err
	case "matar":
		return s.kill()
	}
	return nil, fmt.Errorf("operação desconhecida: %s", name)
}

func (s *Studio) exec(req request) (object, error) {
	x := s.sessions[req.Sessao]
	if x == nil {
		return nil, errors.New("sessão desconhecida")
	}
	results, err := x.Exec(req.SQL)
	out := []object{}
	for _, r := range results {
		rows := [][]any{}
		for _, row := range r.Rows[:min(len(r.Rows), maxRows)] {
			cells := make([]any, len(row)) // NULL continua nil
			for i, v := range row {
				if !v.IsNull() {
					cells[i] = v.String()
				}
			}
			rows = append(rows, cells)
		}
		out = append(out, object{"colunas": r.Columns, "linhas": rows, "total": len(r.Rows), "mensagem": r.Message})
	}
	return object{"resultados": out}, err
}

// kill abandona o banco sem fechá-lo e o reabre a partir dos arquivos.
func (s *Studio) kill() (object, error) {
	if s.mem == nil {
		return nil, errors.New("disponível só no banco em memória")
	}
	// Garante que os registros ainda sem COMMIT cheguem ao arquivo do WAL.
	if _, err := s.db.Inspect(0, 1, 1, 1); err != nil {
		return nil, err
	}
	if err := s.openMemory(s.mem.clone()); err != nil {
		return nil, err
	}
	r := s.db.Recovery()
	return object{"mensagem": fmt.Sprintf(
		"Processo morto e banco reaberto. O WAL tinha %d registros: %d transações refeitas, %d sem COMMIT descartadas.",
		r.Frames, r.Committed, r.Discarded)}, nil
}

func (s *Studio) state(space uint32) (object, error) {
	in, err := s.db.Inspect(space, maxNodes, maxVersions, maxFrames)
	if err != nil {
		return nil, err
	}
	stats, err := s.db.Stats()
	if err != nil {
		return nil, err
	}
	sel := in.Spaces[in.Selected]
	names := map[uint32]engine.Space{}
	spaces := []object{}
	for _, sp := range in.Spaces {
		names[sp.ID] = sp
		spaces = append(spaces, object{"id": sp.ID, "nome": sp.Name, "tipo": sp.Kind})
	}

	nodes := []object{}
	for _, n := range in.Nodes {
		keys := []object{}
		for _, k := range n.Keys {
			if !n.Leaf {
				keys = append(keys, object{"chave": sel.Key(mvcc.SeparatorKey(k))})
				continue
			}
			key, ts, err := mvcc.SplitKey(k)
			if err != nil {
				return nil, err
			}
			keys = append(keys, object{"chave": sel.Key(key), "ts": ts})
		}
		children := n.Children
		if children == nil {
			children = []pager.PageID{}
		}
		nodes = append(nodes, object{"pagina": n.ID, "folha": n.Leaf, "nivel": n.Depth, "usado": n.Used,
			"proxima": n.Next, "filhos": children, "chaves": keys})
	}

	versions := []object{}
	for _, v := range in.Versions {
		versions = append(versions, object{"chave": sel.Key(v.Key), "ts": v.TS, "viva": v.Live, "linha": sel.Row(v.Data)})
	}

	frames := []object{}
	for _, f := range in.Frames {
		o := object{"lsn": f.LSN, "tx": f.Tx, "tipo": f.Type.String(), "bytes": f.Size}
		if w := f.Write; w != nil {
			sp, known := names[w.Space]
			if !known { // tabela criada por uma transação ainda aberta
				sp = engine.Space{Name: fmt.Sprintf("espaço %d", w.Space)}
				o["chave"] = ""
			} else {
				o["chave"] = sp.Key(w.Key)
			}
			o["espaco"], o["apaga"] = sp.Name, w.Delete
		}
		if f.TS > 0 {
			o["ts"] = f.TS
		}
		frames = append(frames, o)
	}

	sessions := object{}
	for name, x := range s.sessions {
		tx, ts, open := x.Snapshot()
		sessions[name] = object{"aberta": open, "tx": tx, "snapshot": ts}
	}
	return object{
		"memoria": s.mem != nil, "espacos": spaces, "espaco": sel.ID, "capacidade": btree.Capacity,
		"nos": nodes, "maisNos": in.MoreNodes, "versoes": versions, "maisVersoes": in.MoreVersions,
		"wal": frames, "walTotal": in.FrameTotal, "walBytes": in.WALBytes, "ultimoCommit": in.LastTS,
		"paginas": stats.PageCount, "livres": stats.FreeCount, "sujas": stats.Dirty, "checkpoint": stats.CheckpointSeq,
		"sessoes": sessions,
	}, nil
}
