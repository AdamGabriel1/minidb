package engine

import (
	"errors"
	"sync"

	"minidb/internal/mvcc"
	"minidb/internal/sql"
)

var (
	// ErrTxAborted: um comando anterior falhou e a transação já foi desfeita. A
	// sessão exige ROLLBACK para que os comandos seguintes de um roteiro não
	// sejam confirmados um a um, fora da transação a que pertenciam.
	ErrTxAborted = errors.New("transação abortada por um erro anterior; use ROLLBACK")
	ErrInTx      = errors.New("já existe uma transação aberta")
	ErrNoTx      = errors.New("não há transação aberta")
)

// Session executa SQL com no máximo uma transação explícita aberta. Fora dela,
// cada comando é uma transação própria.
type Session struct {
	db *DB

	mu     sync.Mutex
	tx     *mvcc.Tx
	failed bool
}

func (db *DB) Session() *Session { return &Session{db: db} }

// Exec é um atalho para uma sessão descartável. Uma transação que o texto deixe
// aberta é desfeita.
func (db *DB) Exec(query string) ([]*sql.Result, error) {
	s := db.Session()
	defer s.Close()
	return s.Exec(query)
}

// Close desfaz a transação aberta, se houver.
func (s *Session) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.end()
}

func (s *Session) end() {
	if s.tx != nil {
		if leave, err := s.db.enter(); err == nil {
			s.tx.Rollback()
			leave()
		}
	}
	s.tx, s.failed = nil, false
}

// InTx informa se há uma transação explícita aberta, mesmo que abortada.
func (s *Session) InTx() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tx != nil
}

// Exec analisa todo o texto antes de executar qualquer parte dele. Os comandos
// rodam em ordem até o primeiro erro; os resultados anteriores são devolvidos
// junto com ele.
//
// Dentro de uma transação explícita, erros de sintaxe e semânticos a deixam
// intacta, porque nada chegou a executar. Qualquer outro erro a aborta.
func (s *Session) Exec(query string) ([]*sql.Result, error) {
	stmts, err := sql.Parse(query)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*sql.Result
	for _, stmt := range stmts {
		r, err := s.exec(stmt)
		if err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, nil
}

func (s *Session) exec(stmt sql.Statement) (*sql.Result, error) {
	switch stmt.(type) {
	case *sql.Rollback:
		if s.tx == nil {
			return nil, ErrNoTx
		}
		s.end()
		return &sql.Result{Message: "transação desfeita"}, nil
	}
	leave, err := s.db.enter()
	if err != nil {
		return nil, err
	}
	defer leave()
	if s.failed {
		return nil, ErrTxAborted
	}
	switch stmt.(type) {
	case *sql.Begin:
		if s.tx != nil {
			return nil, ErrInTx
		}
		if s.tx, err = s.db.mgr.Begin(); err != nil {
			return nil, err
		}
		return &sql.Result{Message: "transação iniciada"}, nil
	case *sql.Commit:
		if s.tx == nil {
			return nil, ErrNoTx
		}
		tx := s.tx
		s.tx = nil
		if err := s.db.commit(tx); err != nil {
			return nil, err
		}
		return &sql.Result{Message: "transação confirmada"}, nil
	}

	if s.tx != nil {
		r, err := sql.Execute(stmt, storage{s.db, s.tx})
		if err != nil && !errors.Is(err, sql.ErrSemantic) {
			s.tx.Rollback()
			s.failed = true
		}
		return r, err
	}
	tx, err := s.db.mgr.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() // sem efeito depois do Commit
	r, err := sql.Execute(stmt, storage{s.db, tx})
	if err != nil {
		return nil, err
	}
	if err := s.db.commit(tx); err != nil {
		return nil, err
	}
	return r, nil
}

func (db *DB) commit(tx *mvcc.Tx) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	// O commit já está durável. Se o checkpoint falhar, o gerenciador entra em
	// estado de falha e a próxima operação o informa; devolver o erro aqui
	// faria um commit bem-sucedido parecer perdido.
	_ = db.autoCheckpoint()
	return nil
}
