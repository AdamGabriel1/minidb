package tests

import (
	"errors"
	"path/filepath"
	"testing"

	"minidb/internal/engine"
	"minidb/internal/pager"
)

func newPager(t testing.TB, fsys *memFS, capacity int) *pager.Pager {
	t.Helper()
	if fsys.names["db"] == nil {
		if err := pager.Create(fsys, "db"); err != nil {
			t.Fatal(err)
		}
	}
	f, err := fsys.Open("db", false)
	if err != nil {
		t.Fatal(err)
	}
	pg, err := pager.Open(f, capacity)
	if err != nil {
		t.Fatal(err)
	}
	return pg
}

func flushPager(t testing.TB, pg *pager.Pager) {
	t.Helper()
	_, imgs := pg.BeginCheckpoint()
	if err := pg.FinishCheckpoint(imgs); err != nil {
		t.Fatal(err)
	}
}

func TestPagerCacheRespectsPinsAndDirtyPages(t *testing.T) {
	pg := newPager(t, newMemFS(), 8)
	var ids []pager.PageID
	for i := 0; i < 40; i++ {
		p, err := pg.Allocate(pager.TypeLeaf)
		if err != nil {
			t.Fatal(err)
		}
		p.Data[100] = byte(i)
		ids = append(ids, p.ID)
		pg.Unpin(p, true)
	}
	if s := pg.Stats(); s.Dirty != 40 || s.Cached != 40 {
		t.Fatalf("páginas sujas não podem ser despejadas: %+v", s)
	}
	flushPager(t, pg)
	if s := pg.Stats(); s.Dirty != 0 || s.Cached != 8 {
		t.Fatalf("o checkpoint deveria reduzir o cache à capacidade: %+v", s)
	}

	pinned, err := pg.Get(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids[1:] {
		p, err := pg.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		if p.Data[100] != byte(id-ids[0]) {
			t.Fatalf("página %d relida com conteúdo errado", id)
		}
		pg.Unpin(p, false)
	}
	again, err := pg.Get(ids[0])
	if err != nil {
		t.Fatal(err)
	}
	if again != pinned {
		t.Fatal("uma página fixada foi despejada")
	}
	pg.Unpin(again, false)
	pg.Unpin(pinned, false)
}

func TestPagerEvictsLeastRecentlyUsed(t *testing.T) {
	pg := newPager(t, newMemFS(), 8)
	var ids []pager.PageID
	for i := 0; i < 9; i++ {
		p, _ := pg.Allocate(pager.TypeLeaf)
		ids = append(ids, p.ID)
		pg.Unpin(p, true)
	}
	flushPager(t, pg)
	touch := func(id pager.PageID) (miss bool) {
		before := pg.Stats().Misses
		p, err := pg.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		pg.Unpin(p, false)
		return pg.Stats().Misses != before
	}
	for _, id := range ids[:8] {
		touch(id)
	}
	touch(ids[0]) // renova a mais antiga
	touch(ids[8]) // força um despejo: deve sair ids[1]
	if touch(ids[0]) {
		t.Fatal("a página usada há pouco foi despejada")
	}
	if !touch(ids[1]) {
		t.Fatal("a página menos usada deveria ter sido despejada")
	}
}

func TestPagerDetectsCorruptionOnDisk(t *testing.T) {
	fsys := newMemFS()
	pg := newPager(t, fsys, 8)
	p, _ := pg.Allocate(pager.TypeLeaf)
	id := p.ID
	pg.Unpin(p, true)
	flushPager(t, pg)
	fsys.names["db"].data[int(id)*pager.PageSize+2000] ^= 1
	if _, err := newPager(t, fsys, 8).Get(id); !errors.Is(err, pager.ErrChecksum) {
		t.Fatalf("esperado ErrChecksum, veio %v", err)
	}
}

func TestPagerFreeListReuseAndDoubleFree(t *testing.T) {
	pg := newPager(t, newMemFS(), 8)
	var ids []pager.PageID
	for i := 0; i < 5; i++ {
		p, _ := pg.Allocate(pager.TypeLeaf)
		ids = append(ids, p.ID)
		pg.Unpin(p, true)
	}
	for _, id := range ids {
		if err := pg.Free(id); err != nil {
			t.Fatal(err)
		}
	}
	if err := pg.Free(ids[2]); !errors.Is(err, pager.ErrCorrupt) {
		t.Fatalf("liberação dupla aceita: %v", err)
	}
	if free, err := pg.FreePages(); err != nil || len(free) != 5 {
		t.Fatalf("free list = %v, %v", free, err)
	}
	before := pg.Meta().PageCount
	for range ids {
		p, err := pg.Allocate(pager.TypeOverflow)
		if err != nil {
			t.Fatal(err)
		}
		pg.Unpin(p, true)
	}
	if pg.Meta().PageCount != before {
		t.Fatal("o arquivo cresceu com páginas livres disponíveis")
	}
}

func TestRealFilesAreLockedAndPersist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	db, err := engine.Open(path, engine.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Open(path, engine.Options{}); !errors.Is(err, pager.ErrLocked) {
		t.Fatalf("segunda abertura deveria falhar com ErrLocked, veio %v", err)
	}
	exec(t, db, "CREATE TABLE t (id INT PRIMARY KEY); INSERT INTO t VALUES (1), (2)")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if db, err = engine.Open(path, engine.Options{}); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	expect(t, db, "SELECT * FROM t", "1", "2")
}
