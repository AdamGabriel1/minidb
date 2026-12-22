package tests

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"sort"
	"testing"

	"minidb/internal/btree"
	"minidb/internal/pager"
)

type treeModel struct {
	t    testing.TB
	fs   *memFS
	pg   *pager.Pager
	tree *btree.Tree
	want map[string][]byte
}

func newTreeModel(t testing.TB) *treeModel {
	m := &treeModel{t: t, fs: newMemFS(), want: map[string][]byte{}}
	m.pg = newPager(t, m.fs, 16)
	var err error
	if m.tree, err = btree.Create(m.pg); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m *treeModel) put(k, v []byte) {
	m.t.Helper()
	_, exists := m.want[string(k)]
	first, second := m.tree.Insert, m.tree.Update
	wantErr := btree.ErrKeyNotFound
	if exists {
		first, second, wantErr = m.tree.Update, m.tree.Insert, btree.ErrKeyExists
	}
	if err := second(k, v); !errors.Is(err, wantErr) {
		m.t.Fatalf("esperado %v, veio %v", wantErr, err)
	}
	if err := first(k, v); err != nil {
		m.t.Fatal(err)
	}
	m.want[string(k)] = bytes.Clone(v)
}

func (m *treeModel) del(k []byte) {
	m.t.Helper()
	_, exists := m.want[string(k)]
	if err := m.tree.Delete(k); exists != (err == nil) || (!exists && !errors.Is(err, btree.ErrKeyNotFound)) {
		m.t.Fatalf("Delete com existe=%v devolveu %v", exists, err)
	}
	delete(m.want, string(k))
}

func (m *treeModel) keys() []string {
	ks := make([]string, 0, len(m.want))
	for k := range m.want {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

// check roda Verify, compara todo o conteúdo e confere que não há página perdida.
func (m *treeModel) check() btree.Report {
	m.t.Helper()
	rep, err := m.tree.Verify()
	if err != nil {
		m.t.Fatal(err)
	}
	free, err := m.pg.FreePages()
	if err != nil {
		m.t.Fatal(err)
	}
	if n := m.pg.Meta().PageCount; int(n) != 1+len(rep.Pages)+len(free) {
		m.t.Fatalf("vazamento: %d páginas, %d na árvore, %d livres", n, len(rep.Pages), len(free))
	}
	if s := m.pg.Stats(); s.Pinned != 0 {
		m.t.Fatalf("%d páginas ficaram fixadas", s.Pinned)
	}
	m.checkRange(nil, nil)
	return rep
}

func (m *treeModel) checkRange(start, end []byte) {
	m.t.Helper()
	ks := m.keys()
	lo := sort.SearchStrings(ks, string(start))
	hi := len(ks)
	if end != nil {
		hi = max(lo, sort.SearchStrings(ks, string(end)))
	}
	c := m.tree.RangeScan(start, end)
	for _, k := range ks[lo:hi] {
		if !c.Next() {
			m.t.Fatalf("a varredura terminou antes de %x: %v", k, c.Err())
		}
		if string(c.Key()) != k || !bytes.Equal(c.Value(), m.want[k]) {
			m.t.Fatalf("varredura: chave %x, esperada %x", c.Key(), k)
		}
	}
	if c.Next() || c.Err() != nil {
		m.t.Fatalf("a varredura devolveu entradas a mais (err=%v)", c.Err())
	}
}

func seqKey(i int) []byte { return []byte(fmt.Sprintf("chave-%08d", i)) }

func TestBTreeDeepSplitsAndMerges(t *testing.T) {
	const n, batch = 6000, 500
	orders := map[string]func(*rand.Rand) []int{
		"crescente": func(*rand.Rand) []int { return seq(n) },
		"decrescente": func(*rand.Rand) []int {
			s := seq(n)
			sort.Sort(sort.Reverse(sort.IntSlice(s)))
			return s
		},
		"aleatória": func(r *rand.Rand) []int { return r.Perm(n) },
	}
	for name, order := range orders {
		t.Run(name, func(t *testing.T) {
			r := rand.New(rand.NewSource(1))
			m := newTreeModel(t)
			// Chaves longas reduzem o fan-out e forçam uma árvore funda.
			key := func(i int) []byte { return append(seqKey(i), bytes.Repeat([]byte{'x'}, 300)...) }
			// O sufixo diferente impede separadores curtos.
			key2 := func(i int) []byte { return append(bytes.Repeat([]byte{'p'}, 300), key(i)...) }
			depth := 0
			for i, k := range order(r) {
				m.put(key2(k), []byte(fmt.Sprint(k)))
				if i%batch == batch-1 {
					depth = max(depth, m.check().Depth)
				}
			}
			if depth < 5 {
				t.Fatalf("profundidade %d não exercita divisões em cascata", depth)
			}
			for i, k := range order(r) {
				m.del(key2(k))
				if i%batch == batch-1 {
					m.check()
				}
			}
			if rep := m.check(); rep.Depth != 1 || rep.Keys != 0 || len(rep.Pages) != 1 {
				t.Fatalf("a árvore vazia deveria voltar a uma folha: %+v", rep)
			}
		})
	}
}

func seq(n int) []int {
	s := make([]int, n)
	for i := range s {
		s[i] = i
	}
	return s
}

func randBytes(r *rand.Rand, n int) []byte {
	b := make([]byte, n)
	r.Read(b)
	return b
}

// Propriedade: sob qualquer sequência de operações com tamanhos variados, a
// árvore se comporta como um mapa ordenado e mantém suas invariantes.
func TestBTreeMatchesModel(t *testing.T) {
	for seed := int64(0); seed < 6; seed++ {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := rand.New(rand.NewSource(seed))
			m := newTreeModel(t)
			for op := 0; op < 6000; op++ {
				growing := (op/1500)%2 == 0
				if ks := len(m.want); ks > 0 && r.Intn(10) < map[bool]int{true: 3, false: 7}[growing] {
					for k := range m.want { // qualquer chave existente
						m.del([]byte(k))
						break
					}
				} else {
					size := r.Intn(40)
					if r.Intn(4) == 0 {
						size = r.Intn(btree.MaxKey + 1)
					}
					val := r.Intn(200)
					if r.Intn(20) == 0 {
						val = r.Intn(20000) // cadeia de overflow
					}
					m.put(randBytes(r, size), randBytes(r, val))
				}
				if op%300 == 299 {
					m.check()
					a, b := randBytes(r, 2), randBytes(r, 2)
					m.checkRange(a, b)
				}
				if op%1000 == 999 {
					flushPager(t, m.pg)
				}
			}
			// Reabre a partir do disco.
			flushPager(t, m.pg)
			root := m.tree.Root()
			m.pg = newPager(t, m.fs, 16)
			m.tree = btree.Open(m.pg, root)
			m.check()
			for k, v := range m.want {
				if got, err := m.tree.Get([]byte(k)); err != nil || !bytes.Equal(got, v) {
					t.Fatalf("Get(%x): %v", k, err)
				}
			}
		})
	}
}

func TestBTreeLimits(t *testing.T) {
	m := newTreeModel(t)
	if err := m.tree.Put(make([]byte, btree.MaxKey+1), nil); !errors.Is(err, btree.ErrKeyTooLarge) {
		t.Fatal(err)
	}
	if err := m.tree.Put([]byte("k"), make([]byte, btree.MaxValue+1)); !errors.Is(err, btree.ErrValueTooLarge) {
		t.Fatal(err)
	}
	m.put(nil, nil) // chave e valor vazios são legítimos
	m.put([]byte("grande"), bytes.Repeat([]byte("z"), 1<<20))
	m.check()
	m.put([]byte("grande"), []byte("pequeno")) // libera a cadeia de overflow
	if rep := m.check(); rep.Overflows != 0 {
		t.Fatalf("sobraram %d páginas de overflow", rep.Overflows)
	}
}

func TestBTreeCursorSurvivesConcurrentRestructuring(t *testing.T) {
	m := newTreeModel(t)
	for i := 0; i < 4000; i += 2 {
		m.put(seqKey(i), bytes.Repeat([]byte{1}, 50))
	}
	c := m.tree.RangeScan(nil, nil)
	next := 0 // chaves pares existem do início ao fim, então nenhuma pode faltar
	for c.Next() {
		if bytes.Equal(c.Key(), seqKey(next)) {
			next += 2
		}
		if next%200 == 0 {
			for j := next + 1; j < next+400 && j < 4000; j += 2 {
				if err := m.tree.Put(seqKey(j), bytes.Repeat([]byte{2}, 300)); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if c.Err() != nil || next != 4000 {
		t.Fatalf("o cursor parou em %d: %v", next, c.Err())
	}
}

// Verify precisa acusar danos; senão, os outros testes não provariam nada.
func TestBTreeVerifyDetectsDamage(t *testing.T) {
	build := func() (*treeModel, []pager.PageID) {
		m := newTreeModel(t)
		for i := 0; i < 2000; i++ {
			m.put(seqKey(i), []byte("v"))
		}
		return m, m.check().Pages
	}
	damage := map[string]func(leaf *pager.Page){
		"ponteiro irmão": func(p *pager.Page) { p.Data[28], p.Data[29] = 0, 0 },
		"ordem das chaves": func(p *pager.Page) {
			p.Data[32], p.Data[33], p.Data[34], p.Data[35] = p.Data[34], p.Data[35], p.Data[32], p.Data[33]
		},
		"ocupação mínima": func(p *pager.Page) { p.Data[24], p.Data[25] = 1, 0 },
	}
	for name, hurt := range damage {
		t.Run(name, func(t *testing.T) {
			m, pages := build()
			for _, id := range pages {
				p, err := m.pg.Get(id)
				if err != nil {
					t.Fatal(err)
				}
				if p.Type() == pager.TypeLeaf {
					hurt(p)
					m.pg.Unpin(p, true)
					break
				}
				m.pg.Unpin(p, false)
			}
			if _, err := m.tree.Verify(); !errors.Is(err, btree.ErrCorrupt) {
				t.Fatalf("o dano passou despercebido: %v", err)
			}
		})
	}
}

func FuzzBTree(f *testing.F) {
	f.Add([]byte("inserir e remover algumas chaves"))
	f.Add(bytes.Repeat([]byte{0, 200, 7, 3, 130, 9}, 200))
	f.Fuzz(func(t *testing.T, prog []byte) {
		m := newTreeModel(t)
		for ; len(prog) >= 3; prog = prog[3:] {
			k := bytes.Repeat([]byte{prog[1]}, int(prog[0]%128)*6)
			k = append(k, prog[2])
			if prog[0] >= 160 {
				m.del(k)
			} else {
				m.put(k, bytes.Repeat([]byte{prog[2]}, int(prog[1])*int(prog[0]%8)))
			}
		}
		m.check()
	})
}
