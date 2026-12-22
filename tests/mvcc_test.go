package tests

import (
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"minidb/internal/engine"
	"minidb/internal/mvcc"
	"minidb/internal/sql"
)

func newTable(t testing.TB) (*memFS, *engine.DB) {
	fsys := newMemFS()
	db := open(t, fsys, noCkpt)
	exec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v INT); INSERT INTO t VALUES (1, 10), (2, 20)")
	return fsys, db
}

func begin(t testing.TB, db *engine.DB) *engine.Session {
	s := db.Session()
	exec(t, s, "BEGIN")
	return s
}

func TestSnapshotIsStableAndSeesOwnWrites(t *testing.T) {
	_, db := newTable(t)
	reader, writer := begin(t, db), begin(t, db)
	exec(t, writer, "UPDATE t SET v = 11 WHERE id = 1; INSERT INTO t VALUES (3, 30); DELETE FROM t WHERE id = 2")
	expect(t, writer, "SELECT * FROM t", "1|11", "3|30")
	expect(t, reader, "SELECT * FROM t", "1|10", "2|20")
	expect(t, db, "SELECT * FROM t", "1|10", "2|20") // nada de leitura suja
	exec(t, writer, "COMMIT")
	expect(t, reader, "SELECT * FROM t", "1|10", "2|20") // nem leitura não repetível
	expect(t, db, "SELECT * FROM t", "1|11", "3|30")
}

func TestWriteWriteConflict(t *testing.T) {
	for name, q := range map[string][2]string{
		"update × update": {"UPDATE t SET v = 0 WHERE id = 1", "UPDATE t SET v = 1 WHERE id = 1"},
		"update × delete": {"UPDATE t SET v = 0 WHERE id = 1", "DELETE FROM t WHERE id = 1"},
		"delete × update": {"DELETE FROM t WHERE id = 1", "UPDATE t SET v = 0 WHERE id = 1"},
		"insert × insert": {"INSERT INTO t VALUES (9, 1)", "INSERT INTO t VALUES (9, 2)"},
	} {
		for _, commitFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/confirmado=%v", name, commitFirst), func(t *testing.T) {
				_, db := newTable(t)
				a, b := begin(t, db), begin(t, db)
				exec(t, a, q[0])
				if commitFirst {
					exec(t, a, "COMMIT")
				}
				if _, err := b.Exec(q[1]); !errors.Is(err, mvcc.ErrWriteConflict) {
					t.Fatalf("esperado ErrWriteConflict, veio %v", err)
				}
				if _, err := b.Exec("SELECT * FROM t"); !errors.Is(err, engine.ErrTxAborted) {
					t.Fatalf("a transação deveria estar abortada, veio %v", err)
				}
				if _, err := b.Exec("COMMIT"); !errors.Is(err, engine.ErrTxAborted) {
					t.Fatalf("COMMIT de transação abortada: %v", err)
				}
				exec(t, b, "ROLLBACK")
				if !commitFirst {
					exec(t, a, "COMMIT")
				}
				verify(t, db)
			})
		}
	}
}

func TestRollbackReleasesKeys(t *testing.T) {
	_, db := newTable(t)
	a := begin(t, db)
	exec(t, a, "UPDATE t SET v = 0 WHERE id = 1; ROLLBACK")
	exec(t, db, "UPDATE t SET v = 5 WHERE id = 1")
	expect(t, db, "SELECT v FROM t WHERE id = 1", "5")
}

func TestDisjointWritesDoNotConflict(t *testing.T) {
	_, db := newTable(t)
	a, b := begin(t, db), begin(t, db)
	exec(t, a, "UPDATE t SET v = 1 WHERE id = 1")
	exec(t, b, "UPDATE t SET v = 2 WHERE id = 2")
	exec(t, a, "COMMIT")
	exec(t, b, "COMMIT")
	expect(t, db, "SELECT * FROM t", "1|1", "2|2")
}

func TestCreateIndexExcludesConcurrentWrites(t *testing.T) {
	_, db := newTable(t)
	w := begin(t, db)
	exec(t, w, "INSERT INTO t VALUES (3, 30)")
	if _, err := db.Exec("CREATE INDEX iv ON t (v)"); !errors.Is(err, mvcc.ErrWriteConflict) {
		t.Fatalf("esperado conflito, veio %v", err)
	}
	exec(t, w, "COMMIT")
	stale := begin(t, db) // abriu antes do índice, logo não o conhece
	expect(t, stale, "SELECT id FROM t", "1", "2", "3")
	exec(t, db, "CREATE INDEX iv ON t (v)")
	if _, err := stale.Exec("INSERT INTO t VALUES (4, 40)"); !errors.Is(err, mvcc.ErrWriteConflict) {
		t.Fatalf("esperado conflito, veio %v", err)
	}
	verify(t, db)
}

// Um fsync parado simula um escritor (ou checkpoint) lento no pior momento. Os
// leitores precisam continuar mesmo assim.
func TestReadersProceedWhileWriterIsStuckInFsync(t *testing.T) {
	for _, op := range []string{"commit", "checkpoint"} {
		t.Run(op, func(t *testing.T) {
			fsys, db := newTable(t)
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			fsys.onSync = func(string) {
				once.Do(func() { close(entered); <-release })
			}
			done := make(chan error, 1)
			go func() {
				if op == "commit" {
					_, err := db.Exec("UPDATE t SET v = 99 WHERE id = 1")
					done <- err
				} else {
					done <- db.Checkpoint()
				}
			}()
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("a operação terminou sem nenhum fsync")
			}
			read := make(chan error, 1)
			go func() {
				rs, err := db.Exec("SELECT v FROM t WHERE id = 1")
				if err == nil && rs[0].Rows[0][0].Int != 10 {
					err = fmt.Errorf("leu %v", rs[0].Rows[0][0])
				}
				read <- err
			}()
			select {
			case err := <-read:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(10 * time.Second):
				t.Error("o leitor ficou bloqueado")
			}
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestVacuumRemovesOnlyInvisibleVersions(t *testing.T) {
	_, db := newTable(t)
	exec(t, db, "CREATE INDEX iv ON t (v)")
	old := begin(t, db)
	expect(t, old, "SELECT * FROM t", "1|10", "2|20")
	for i := 0; i < 500; i++ {
		exec(t, db, fmt.Sprintf("UPDATE t SET v = %d WHERE id = 1", 100+i))
	}
	exec(t, db, "DELETE FROM t WHERE id = 2")
	if _, err := db.Vacuum(); err != nil {
		t.Fatal(err)
	}
	expect(t, old, "SELECT * FROM t", "1|10", "2|20")
	expect(t, old, "SELECT id FROM t WHERE v = 20", "2")
	exec(t, old, "COMMIT")

	n, err := db.Vacuum()
	if err != nil || n < 500 {
		t.Fatalf("removeu %d versões, %v", n, err)
	}
	if n, _ := db.Vacuum(); n != 0 {
		t.Fatalf("o segundo vacuum ainda removeu %d", n)
	}
	expect(t, db, "SELECT * FROM t", "1|599")
	reps, err := db.Verify()
	if err != nil {
		t.Fatal(err)
	}
	keys := 0
	for _, r := range reps {
		keys += r.Keys
	}
	if keys != 4 { // catálogo (tabela e índice), uma linha, uma entrada de índice
		t.Fatalf("restaram %d versões", keys)
	}
}

// retry repete a transação enquanto houver conflito.
func retry(db *engine.DB, fn func(s *engine.Session) error) error {
	for {
		s := db.Session()
		_, err := s.Exec("BEGIN")
		if err == nil {
			err = fn(s)
		}
		if err == nil {
			_, err = s.Exec("COMMIT")
		}
		s.Close()
		if !errors.Is(err, mvcc.ErrWriteConflict) {
			return err
		}
	}
}

func queryInt(e execer, q string) (int64, error) {
	rs, err := e.Exec(q)
	if err != nil {
		return 0, err
	}
	if len(rs[0].Rows) != 1 {
		return 0, fmt.Errorf("%s: %d linhas", q, len(rs[0].Rows))
	}
	return rs[0].Rows[0][0].Int, nil
}

// 16 goroutines: 8 transferem dinheiro entre contas, 6 conferem que a soma nunca
// muda em nenhum snapshot (por tabela e por índice), uma faz vacuum e outra faz
// checkpoint, tudo ao mesmo tempo.
func TestStressSnapshotIsolation(t *testing.T) {
	const accounts, initial, writers, readers = 20, 1000, 8, 6
	transfers := 150
	if testing.Short() {
		transfers = 30
	}
	fsys := newMemFS()
	db, err := engine.Open("db", engine.Options{FS: fsys, CachePages: 16, CheckpointBytes: 64 << 10})
	if err != nil {
		t.Fatal(err)
	}
	exec(t, db, "CREATE TABLE c (id INT PRIMARY KEY, saldo INT, nota TEXT); CREATE INDEX isaldo ON c (saldo)")
	for i := 0; i < accounts; i++ {
		exec(t, db, fmt.Sprintf("INSERT INTO c VALUES (%d, %d, '')", i, initial))
	}

	sum := func(rs []*sql.Result) (n int64) {
		for _, row := range rs[0].Rows {
			n += row[0].Int
		}
		return n
	}
	var stop atomic.Bool
	var reads, moved atomic.Int64
	var wg, wwg sync.WaitGroup
	background := func(fn func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				if err := fn(); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	for w := 0; w < writers; w++ {
		wwg.Add(1)
		go func() {
			defer wwg.Done()
			r := rand.New(rand.NewSource(int64(w)))
			for i := 0; i < transfers; i++ {
				from, to, amount := r.Intn(accounts), r.Intn(accounts-1), int64(r.Intn(50))
				if to >= from {
					to++
				}
				err := retry(db, func(s *engine.Session) error {
					a, err := queryInt(s, fmt.Sprintf("SELECT saldo FROM c WHERE id = %d", from))
					if err != nil {
						return err
					}
					b, err := queryInt(s, fmt.Sprintf("SELECT saldo FROM c WHERE id = %d", to))
					if err != nil {
						return err
					}
					note := strings.Repeat("n", r.Intn(300))
					_, err = s.Exec(fmt.Sprintf("UPDATE c SET saldo = %d, nota = '%s' WHERE id = %d; UPDATE c SET saldo = %d WHERE id = %d",
						a-amount, note, from, b+amount, to))
					return err
				})
				if err != nil {
					t.Error(err)
					return
				}
				moved.Add(1)
			}
		}()
	}
	for i := 0; i < readers; i++ {
		background(func() error {
			s := db.Session()
			defer s.Close()
			var got [3]int64
			for j, q := range []string{"BEGIN; SELECT saldo FROM c", "SELECT saldo FROM c WHERE saldo > -1000000", "SELECT saldo FROM c"} {
				rs, err := s.Exec(q)
				if err != nil {
					return err
				}
				got[j] = sum(rs[len(rs)-1:])
			}
			for _, g := range got {
				if g != accounts*initial {
					return fmt.Errorf("snapshot inconsistente: %v", got)
				}
			}
			reads.Add(1)
			return nil
		})
	}
	background(func() error { _, err := db.Vacuum(); return err })
	background(func() error { time.Sleep(2 * time.Millisecond); return db.Checkpoint() })
	wwg.Wait()
	stop.Store(true)
	wg.Wait()
	if t.Failed() {
		return
	}
	if moved.Load() != int64(writers*transfers) || reads.Load() == 0 {
		t.Fatalf("%d transferências, %d leituras", moved.Load(), reads.Load())
	}
	verify(t, db)
	db2 := open(t, fsys.kill(), noCkpt) // e tudo sobrevive à morte do processo
	verify(t, db2)
	if got := sum([]*sql.Result{exec(t, db2, "SELECT saldo FROM c")}); got != accounts*initial {
		t.Fatalf("soma após recuperação: %d", got)
	}
}

// Atualização perdida: 16 goroutines incrementam o mesmo contador.
func TestStressNoLostUpdates(t *testing.T) {
	_, db := newTable(t)
	const workers, each = 16, 25
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < each; i++ {
				err := retry(db, func(s *engine.Session) error {
					v, err := queryInt(s, "SELECT v FROM t WHERE id = 1")
					if err != nil {
						return err
					}
					_, err = s.Exec(fmt.Sprintf("UPDATE t SET v = %d WHERE id = 1", v+1))
					return err
				})
				if err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	expect(t, db, "SELECT v FROM t WHERE id = 1", fmt.Sprint(10+workers*each))
}

func TestCloseWaitsAndRefusesLaterUse(t *testing.T) {
	_, db := newTable(t)
	s := begin(t, db)
	exec(t, s, "UPDATE t SET v = 0 WHERE id = 1")
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if _, err := db.Exec("SELECT * FROM t"); err != nil {
					if !errors.Is(err, engine.ErrClosed) {
						t.Error(err)
					}
					return
				}
			}
		}()
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	s.Close()
	if err := db.Close(); !errors.Is(err, engine.ErrClosed) {
		t.Fatal(err)
	}
}
