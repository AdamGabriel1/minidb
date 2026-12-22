package tests

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"minidb/internal/engine"
	"minidb/internal/mvcc"
	"minidb/internal/pager"
	"minidb/internal/wal"
)

const noCkpt = -1

func TestRecoveryRedoesCommittedAndDiscardsUncommitted(t *testing.T) {
	fsys := newMemFS()
	db := open(t, fsys, noCkpt)
	exec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v TEXT); CREATE INDEX iv ON t (v)")
	exec(t, db, "INSERT INTO t VALUES (1, 'a'), (2, 'b'), (3, 'c')")

	open1, aborted := db.Session(), db.Session()
	exec(t, open1, "BEGIN; UPDATE t SET v = 'perdido' WHERE id = 1; INSERT INTO t VALUES (10, 'perdido')")
	exec(t, aborted, "BEGIN; DELETE FROM t WHERE id = 2; ROLLBACK")
	exec(t, db, "UPDATE t SET v = 'novo' WHERE id = 3") // o fsync leva junto os registros acima

	db2 := open(t, fsys.kill(), noCkpt)
	rep := db2.Recovery()
	if rep.Committed != 4 || rep.Discarded != 1 || rep.Aborted != 1 {
		t.Fatalf("relatório inesperado: %+v", rep)
	}
	expect(t, db2, "SELECT * FROM t", "1|a", "2|b", "3|novo")
	expect(t, db2, "SELECT id FROM t WHERE v = 'novo'", "3")
	expect(t, db2, "SELECT id FROM t WHERE v = 'perdido'")
	verify(t, db2)
}

func TestRecoveryIsIdempotent(t *testing.T) {
	fsys := newMemFS()
	db := open(t, fsys, noCkpt)
	exec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v INT)")
	for i := 0; i < 50; i++ {
		exec(t, db, fmt.Sprintf("INSERT INTO t VALUES (%d, %d)", i, i*i))
	}
	image := fsys.kill()
	want := rowStrings(exec(t, open(t, image.kill(), noCkpt), "SELECT * FROM t"))
	// O arquivo de dados recuperado, com o WAL antigo de volta: é o que se vê
	// se a queda ocorrer antes de o truncamento se tornar durável.
	once := image.kill()
	open(t, once, noCkpt)
	twice := once.kill()
	twice.names["db-wal"].data = append([]byte(nil), image.names["db-wal"].data...)
	db2 := open(t, twice, noCkpt)
	expect(t, db2, "SELECT * FROM t", want...)
	verify(t, db2)
}

// walFixture cria um log com três commits e devolve o disco e onde começa o
// último commit.
func walFixture(t *testing.T) (*memFS, int) {
	fsys := newMemFS()
	db := open(t, fsys, noCkpt)
	exec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v TEXT)")
	exec(t, db, "INSERT INTO t VALUES (1, 'um')")
	cut := len(fsys.names["db-wal"].data)
	exec(t, db, "INSERT INTO t VALUES (2, 'dois')")
	return fsys.kill(), cut
}

func TestRecoveryFromLogTruncatedAtEveryByte(t *testing.T) {
	image, cut := walFixture(t)
	full := len(image.names["db-wal"].data)
	for n := cut; n <= full; n++ {
		disk := image.kill()
		disk.names["db-wal"].data = disk.names["db-wal"].data[:n]
		db := open(t, disk, noCkpt)
		if n < full {
			expect(t, db, "SELECT id FROM t", "1")
		} else {
			expect(t, db, "SELECT id FROM t", "1", "2")
		}
		verify(t, db)
		exec(t, db, "INSERT INTO t VALUES (3, 'segue funcionando')")
	}
}

func TestRecoveryCRCRejectsEveryCorruptedByte(t *testing.T) {
	image, cut := walFixture(t)
	for i := cut; i < len(image.names["db-wal"].data); i++ {
		disk := image.kill()
		disk.names["db-wal"].data[i] ^= 0x40
		db := open(t, disk, noCkpt)
		if db.Recovery().TornBytes == 0 {
			t.Fatalf("byte %d corrompido e nada foi descartado", i)
		}
		expect(t, db, "SELECT id FROM t", "1")
		verify(t, db)
	}
}

func TestRecoveryFlagsCorruptionInTheMiddle(t *testing.T) {
	image, _ := walFixture(t)
	data := image.names["db-wal"].data
	at := bytes.Index(data, []byte("um")) // dentro do segundo commit
	data[at] ^= 0xFF
	db := open(t, image, noCkpt)
	if !db.Recovery().Suspicious {
		t.Fatal("há frames válidos depois do corrompido; deveria sinalizar")
	}
	tail := image.names["db-wal-suspeito"]
	if tail == nil || !bytes.Contains(tail.data, []byte("dois")) {
		t.Fatal("a cauda descartada não foi preservada")
	}
	expect(t, db, "SELECT id FROM t")
	verify(t, db)
}

func TestWALWithoutDatabaseIsRefused(t *testing.T) {
	image, _ := walFixture(t)
	delete(image.names, "db")
	if _, err := engine.Open("db", engine.Options{FS: image}); err == nil {
		t.Fatal("deveria recusar um WAL órfão")
	}
	if image.names["db"] != nil {
		t.Fatal("criou um banco por cima do WAL órfão")
	}
}

func TestCorruptWALHeaderIsReported(t *testing.T) {
	image, _ := walFixture(t)
	image.names["db-wal"].data[0] ^= 1
	if _, err := engine.Open("db", engine.Options{FS: image}); !errors.Is(err, wal.ErrHeader) {
		t.Fatalf("esperado ErrHeader, veio %v", err)
	}
}

func TestCheckpointKeepsOpenTransactions(t *testing.T) {
	fsys := newMemFS()
	db := open(t, fsys, noCkpt)
	exec(t, db, "CREATE TABLE t (id INT PRIMARY KEY, v INT); INSERT INTO t VALUES (1, 1), (2, 2)")
	s := db.Session()
	exec(t, s, "BEGIN; UPDATE t SET v = 10 WHERE id = 1; UPDATE t SET v = 11 WHERE id = 1")
	before := len(fsys.names["db-wal"].data)
	if err := db.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if after := len(fsys.names["db-wal"].data); after >= before {
		t.Fatalf("o WAL não encolheu: %d → %d", before, after)
	}
	exec(t, s, "UPDATE t SET v = 20 WHERE id = 2; COMMIT")
	db2 := open(t, fsys.kill(), noCkpt)
	expect(t, db2, "SELECT * FROM t", "1|11", "2|20")
	verify(t, db2)
}

func TestIOFailurePoisonsUntilReopen(t *testing.T) {
	fsys := newMemFS()
	db := open(t, fsys, noCkpt)
	exec(t, db, "CREATE TABLE t (id INT PRIMARY KEY); INSERT INTO t VALUES (1)")
	fsys.limit = fsys.ops + 1
	if _, err := db.Exec("INSERT INTO t VALUES (2)"); !errors.Is(err, mvcc.ErrFailed) {
		t.Fatalf("esperado ErrFailed, veio %v", err)
	}
	fsys.limit = 0 // o disco voltou, mas o estado em memória não é confiável
	if _, err := db.Exec("SELECT * FROM t"); !errors.Is(err, mvcc.ErrFailed) {
		t.Fatalf("deveria seguir recusando, veio %v", err)
	}
}

// crashRun aplica uma carga determinística, mantendo ao lado o resultado
// esperado, até o disco falhar.
type crashRun struct {
	db        *engine.DB
	committed map[int]string // último estado confirmado ao cliente
	maybe     map[int]string // estado se o commit em curso tiver se tornado durável
	created   bool
}

func clone(m map[int]string) map[int]string {
	out := map[int]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (c *crashRun) run(fsys *memFS, seed int64) error {
	r := rand.New(rand.NewSource(seed))
	c.committed = map[int]string{}
	var err error
	if c.db, err = engine.Open("db", engine.Options{FS: fsys, CachePages: 8, CheckpointBytes: 24 << 10}); err != nil {
		return err
	}
	if _, err = c.db.Exec("CREATE TABLE t (id INT PRIMARY KEY, v TEXT); CREATE INDEX iv ON t (v)"); err != nil {
		return err
	}
	c.created = true
	other := c.db.Session() // transação que nunca confirma
	if _, err = other.Exec("BEGIN; INSERT INTO t VALUES (-1, 'fantasma')"); err != nil {
		return err
	}
	for i := 0; i < 80; i++ {
		s := c.db.Session()
		next := clone(c.committed)
		q := []string{"BEGIN"}
		for j := 0; j < 1+r.Intn(6); j++ {
			id := r.Intn(60)
			v := fmt.Sprintf("v%d-%s", r.Intn(1000), strings.Repeat("y", r.Intn(400)))
			switch _, ok := next[id]; {
			case !ok:
				q = append(q, fmt.Sprintf("INSERT INTO t VALUES (%d, '%s')", id, v))
				next[id] = v
			case r.Intn(3) == 0:
				q = append(q, fmt.Sprintf("DELETE FROM t WHERE id = %d", id))
				delete(next, id)
			default:
				q = append(q, fmt.Sprintf("UPDATE t SET v = '%s' WHERE id = %d", v, id))
				next[id] = v
			}
		}
		if _, err := s.Exec(strings.Join(q, ";")); err != nil {
			return err
		}
		c.maybe = next
		if _, err := s.Exec("COMMIT"); err != nil {
			return err
		}
		c.committed, c.maybe = next, nil
		switch r.Intn(12) {
		case 0:
			_, err = c.db.Vacuum()
		case 1:
			err = c.db.Checkpoint()
		}
		if err != nil {
			return err
		}
	}
	return c.db.Close()
}

func modelRows(m map[int]string) string {
	ids := make([]int, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	var b strings.Builder
	for _, id := range ids {
		fmt.Fprintf(&b, "%d|%s\n", id, m[id])
	}
	return b.String()
}

// Queda de energia em cada operação de disco da carga, com perda e escrita
// parcial de tudo que não foi sincronizado, e às vezes uma segunda queda durante
// a própria recuperação. Depois de reabrir, exatamente os commits confirmados
// devem estar lá, e a estrutura inteira deve estar íntegra.
func TestCrashAtEveryDiskOperation(t *testing.T) {
	seeds, stride := 3, 1
	if testing.Short() {
		seeds, stride = 1, 5
	}
	for seed := 0; seed < seeds; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			dry := newMemFS()
			if err := (&crashRun{}).run(dry, int64(seed)); err != nil {
				t.Fatal(err)
			}
			total := dry.ops
			if total < 200 {
				t.Fatalf("a carga só faz %d operações de disco", total)
			}
			for at := 1; at <= total; at += stride {
				r := rand.New(rand.NewSource(int64(seed*1_000_000 + at)))
				fsys := newMemFS()
				fsys.limit = at
				var c crashRun
				if err := c.run(fsys, int64(seed)); err == nil {
					t.Fatalf("a queda na operação %d passou despercebida", at)
				}
				disk := fsys.crash(r)
				for r.Intn(2) == 0 { // queda durante a recuperação
					disk.limit = 1 + r.Intn(20)
					if db, err := engine.Open("db", engine.Options{FS: disk, CachePages: 8}); err == nil {
						_ = db.Close()
					}
					disk = disk.crash(r)
				}
				db := open(t, disk, noCkpt)
				if _, err := db.Verify(); err != nil {
					t.Fatalf("queda em %d: %v", at, err)
				}
				tables, err := db.Tables()
				if err != nil {
					t.Fatal(err)
				}
				if len(tables) == 0 {
					if c.created {
						t.Fatalf("queda em %d: a tabela confirmada sumiu", at)
					}
					continue
				}
				got := strings.Join(rowStrings(exec(t, db, "SELECT * FROM t")), "\n")
				if got != "" {
					got += "\n"
				}
				if got != modelRows(c.committed) && (c.maybe == nil || got != modelRows(c.maybe)) {
					t.Fatalf("queda em %d: o estado recuperado não corresponde ao confirmado", at)
				}
			}
		})
	}
}

type pageRecorder struct {
	nopHandler
	got []pager.Image
}

func (p *pageRecorder) RestorePage(img pager.Image) error {
	p.got = append(p.got, img)
	return nil
}

// Queda no meio de um checkpoint e, depois, outro completo com o mesmo número:
// as imagens órfãs do primeiro não podem ser aplicadas.
func TestOrphanCheckpointImagesAreIgnored(t *testing.T) {
	img := func(id pager.PageID, fill byte) pager.Image {
		return pager.Image{ID: id, Data: bytes.Repeat([]byte{fill}, pager.PageSize)}
	}
	file := &memFile{fs: newMemFS()}
	reopen := func() (*wal.Log, wal.Report) {
		log, rep, err := wal.Open(file, nil)
		if err != nil {
			t.Fatal(err)
		}
		return log, rep
	}
	log, _ := reopen()
	if err := log.Checkpoint(1, []pager.Image{img(5, 'a'), img(6, 'a')}); err != nil {
		t.Fatal(err)
	}
	file.data = file.data[:len(file.data)-1] // o registro CHECKPOINT não chegou inteiro
	log, _ = reopen()
	if err := log.Checkpoint(1, []pager.Image{img(5, 'b')}); err != nil {
		t.Fatal(err)
	}
	log, rep := reopen()
	var rec pageRecorder
	if err := log.Recover(&rep, &rec); err != nil {
		t.Fatal(err)
	}
	if len(rec.got) != 1 || rec.got[0].ID != 5 || rec.got[0].Data[0] != 'b' {
		t.Fatalf("%d imagens aplicadas, esperada só a do checkpoint completo", len(rec.got))
	}
}

// Depois de descartar a cauda, um frame novo do mesmo tamanho termina exatamente
// onde começava um frame antigo ainda válido. Ele não pode ressuscitar.
func TestDiscardedTailNeverComesBack(t *testing.T) {
	file := &memFile{fs: newMemFS()}
	reopen := func() (*wal.Log, wal.Report) {
		log, rep, err := wal.Open(file, nil)
		if err != nil {
			t.Fatal(err)
		}
		return log, rep
	}
	log, _ := reopen()
	_, _ = log.Begin(1), log.Begin(2)
	if err := log.Sync(); err != nil {
		t.Fatal(err)
	}
	file.data[wal.FileHeaderSize] ^= 1 // corrompe o primeiro frame
	log, rep := reopen()
	if rep.Frames != 0 || !rep.Suspicious {
		t.Fatalf("%+v", rep)
	}
	_ = log.Begin(3)
	if err := log.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, rep = reopen(); rep.Frames != 1 {
		t.Fatalf("%d frames, esperado 1", rep.Frames)
	}
}

type nopHandler struct{}

func (nopHandler) RestorePage(pager.Image) error  { return nil }
func (nopHandler) PagesRestored() error           { return nil }
func (nopHandler) Redo(uint64, []wal.Write) error { return nil }

// Bytes arbitrários no lugar do WAL podem dar erro, mas nunca pânico.
func FuzzWAL(f *testing.F) {
	fsys := newMemFS()
	db := open(f, fsys, noCkpt)
	exec(f, db, "CREATE TABLE t (id INT PRIMARY KEY); INSERT INTO t VALUES (1)")
	f.Add(fsys.names["db-wal"].data)
	f.Add([]byte("MDBWAL"))
	f.Fuzz(func(t *testing.T, data []byte) {
		file := &memFile{fs: newMemFS(), data: data}
		log, rep, err := wal.Open(file, func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err })
		if err != nil {
			return
		}
		_ = log.Recover(&rep, nopHandler{})
	})
}
