package pager

import (
	"container/list"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
)

// Pager é seguro para uso concorrente. As operações que alteram a estrutura do
// arquivo (Allocate, Free, UpdateMeta, BeginCheckpoint…FinishCheckpoint) devem
// ser serializadas entre si por quem chama; em minidb quem faz isso é a trava de
// commit do pacote mvcc.
type Pager struct {
	file File

	mu       sync.Mutex
	meta     Meta
	capacity int
	frames   map[PageID]*Page
	dirty    map[PageID]*Page
	lru      *list.List // só páginas limpas e sem pin; a frente é a mais recente
	stats    Stats
}

// Stats descreve o cache.
type Stats struct {
	Hits, Misses, Evictions   uint64
	Cached, Dirty, Pinned     int
	PageCount, FreeCount      uint32
	CheckpointSeq, LastCommit uint64
}

// Create grava um banco vazio em name de forma atômica: ou o arquivo aparece
// completo, ou não aparece.
func Create(fsys FS, name string) error {
	tmp := name + "-new"
	f, err := fsys.Open(tmp, true)
	if err != nil {
		return err
	}
	m := Meta{PageCount: 1, NextTxID: 1}
	err = f.Truncate(0)
	if err == nil {
		_, err = f.WriteAt(m.encode(), 0)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := fsys.Rename(tmp, name); err != nil {
		return err
	}
	return fsys.SyncDir(name)
}

// Open assume a posse de f. capacity é o número de páginas limpas que o cache
// tenta manter. Páginas fixadas ou sujas não podem ser despejadas, então o cache
// passa desse limite se for preciso; ver o comentário do pacote.
func Open(f File, capacity int) (*Pager, error) {
	b := make([]byte, PageSize)
	if n, err := f.ReadAt(b, 0); n < PageSize {
		if err == nil || errors.Is(err, io.EOF) {
			err = ErrNotADB
		}
		return nil, err
	}
	m, err := decodeMeta(b)
	if err != nil {
		return nil, err
	}
	return &Pager{
		file: f, meta: m, capacity: max(capacity, 8),
		frames: map[PageID]*Page{}, dirty: map[PageID]*Page{}, lru: list.New(),
	}, nil
}

// Close não grava páginas sujas: durabilidade é papel do checkpoint.
func (p *Pager) Close() error { return p.file.Close() }

func (p *Pager) Meta() Meta {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.meta
}

// UpdateMeta altera a página meta em memória; o próximo checkpoint a persiste.
func (p *Pager) UpdateMeta(fn func(*Meta)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn(&p.meta)
}

func (p *Pager) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.stats
	s.Cached, s.Dirty = len(p.frames), len(p.dirty)
	for _, f := range p.frames {
		if f.pins > 0 {
			s.Pinned++
		}
	}
	s.PageCount, s.FreeCount = p.meta.PageCount, p.meta.FreeCount
	s.CheckpointSeq, s.LastCommit = p.meta.CheckpointSeq, p.meta.LastCommitTS
	return s
}

// Get devolve a página fixada. Todo Get exige um Unpin.
func (p *Pager) Get(id PageID) (*Page, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.get(id)
}

func (p *Pager) get(id PageID) (*Page, error) {
	if id == 0 || uint32(id) >= p.meta.PageCount {
		return nil, fmt.Errorf("%w: id %d fora do arquivo (%d páginas)", ErrCorrupt, id, p.meta.PageCount)
	}
	if f := p.frames[id]; f != nil {
		p.stats.Hits++
		p.pin(f)
		return f, nil
	}
	p.stats.Misses++
	b := make([]byte, PageSize)
	if n, err := p.file.ReadAt(b, int64(id)*PageSize); n < PageSize {
		return nil, fmt.Errorf("pager: lendo página %d: %w", id, err)
	}
	if err := Validate(id, b); err != nil {
		return nil, err
	}
	f := &Page{ID: id, Data: b, pins: 1}
	p.frames[id] = f
	p.evict()
	return f, nil
}

func (p *Pager) pin(f *Page) {
	f.pins++
	if f.elem != nil {
		p.lru.Remove(f.elem)
		f.elem = nil
	}
}

// Unpin libera a página. dirty informa que Data foi alterado.
func (p *Pager) Unpin(f *Page, dirty bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.unpin(f, dirty)
}

func (p *Pager) unpin(f *Page, dirty bool) {
	if f.pins <= 0 {
		panic(fmt.Sprintf("pager: Unpin sem Get na página %d", f.ID))
	}
	if dirty {
		f.dirty = true
		p.dirty[f.ID] = f
	}
	f.pins--
	p.makeEvictable(f)
	p.evict()
}

func (p *Pager) makeEvictable(f *Page) {
	if f.pins == 0 && !f.dirty && f.elem == nil {
		f.elem = p.lru.PushFront(f)
	}
}

func (p *Pager) evict() {
	for len(p.frames) > p.capacity && p.lru.Len() > 0 {
		f := p.lru.Remove(p.lru.Back()).(*Page)
		f.elem = nil
		delete(p.frames, f.ID)
		p.stats.Evictions++
	}
}

// Allocate devolve uma página zerada, fixada e já marcada como suja,
// reaproveitando a free list antes de crescer o arquivo.
func (p *Pager) Allocate(t PageType) (*Page, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var f *Page
	if head := p.meta.FreeHead; head != 0 {
		var err error
		if f, err = p.get(head); err != nil {
			return nil, err
		}
		if f.Type() != TypeFree {
			p.unpin(f, false)
			return nil, fmt.Errorf("%w: página %d na free list tem tipo %d", ErrCorrupt, head, f.Type())
		}
		p.meta.FreeHead = nextFree(f.Data)
		p.meta.FreeCount--
		clear(f.Data)
	} else {
		if p.meta.PageCount == ^uint32(0) {
			return nil, errors.New("pager: limite de páginas atingido")
		}
		f = &Page{ID: PageID(p.meta.PageCount), Data: make([]byte, PageSize), pins: 1}
		p.meta.PageCount++
		p.frames[f.ID] = f
	}
	initHeader(f.Data, f.ID, t)
	f.dirty = true
	p.dirty[f.ID] = f
	p.evict()
	return f, nil
}

// Free devolve a página à free list. Quem chama garante que ninguém mais a usa.
func (p *Pager) Free(id PageID) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	f, err := p.get(id)
	if err != nil {
		return err
	}
	if f.pins != 1 || f.Type() == TypeFree {
		p.unpin(f, false)
		return fmt.Errorf("%w: liberação inválida da página %d", ErrCorrupt, id)
	}
	clear(f.Data)
	initHeader(f.Data, id, TypeFree)
	binary.LittleEndian.PutUint32(f.Data[HeaderSize:], uint32(p.meta.FreeHead))
	p.meta.FreeHead = id
	p.meta.FreeCount++
	p.unpin(f, true)
	return nil
}

func nextFree(b []byte) PageID { return PageID(binary.LittleEndian.Uint32(b[HeaderSize:])) }

// FreePages percorre a free list e a valida (tipo, tamanho e ausência de ciclo).
func (p *Pager) FreePages() ([]PageID, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var ids []PageID
	for id := p.meta.FreeHead; id != 0; {
		if uint32(len(ids)) >= p.meta.FreeCount {
			return nil, fmt.Errorf("%w: free list maior que o contador (%d)", ErrCorrupt, p.meta.FreeCount)
		}
		f, err := p.get(id)
		if err != nil {
			return nil, err
		}
		t, next := f.Type(), nextFree(f.Data)
		p.unpin(f, false)
		if t != TypeFree {
			return nil, fmt.Errorf("%w: página %d na free list tem tipo %d", ErrCorrupt, id, t)
		}
		ids = append(ids, id)
		id = next
	}
	if uint32(len(ids)) != p.meta.FreeCount {
		return nil, fmt.Errorf("%w: free list com %d páginas, contador %d", ErrCorrupt, len(ids), p.meta.FreeCount)
	}
	return ids, nil
}

// Image é uma cópia selada (com checksum) de uma página.
type Image struct {
	ID   PageID
	Data []byte
}

// BeginCheckpoint avança o número do checkpoint e devolve cópias seladas de
// todas as páginas sujas mais a meta. Copiar permite que leitores continuem
// usando o cache enquanto as imagens são gravadas.
func (p *Pager) BeginCheckpoint() (uint64, []Image) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.meta.CheckpointSeq++
	seq := p.meta.CheckpointSeq
	imgs := make([]Image, 0, len(p.dirty)+1)
	for id, f := range p.dirty {
		b := append([]byte(nil), f.Data...)
		seal(b, seq)
		imgs = append(imgs, Image{id, b})
	}
	imgs = append(imgs, Image{0, p.meta.encode()})
	sort.Slice(imgs, func(i, j int) bool { return imgs[i].ID < imgs[j].ID })
	return seq, imgs
}

// FinishCheckpoint grava as imagens no arquivo de dados, faz fsync e marca as
// páginas como limpas. Só pode ser chamado depois que as imagens estão duráveis
// no WAL.
func (p *Pager) FinishCheckpoint(imgs []Image) error {
	for _, img := range imgs {
		if err := WriteImage(p.file, img); err != nil {
			return err
		}
	}
	if err := p.file.Sync(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for id, f := range p.dirty {
		f.dirty = false
		delete(p.dirty, id)
		p.makeEvictable(f)
	}
	p.evict()
	return nil
}

// WriteImage valida e grava uma imagem na sua posição. A recuperação física usa
// a mesma função antes de o Pager existir.
func WriteImage(f File, img Image) error {
	if err := Validate(img.ID, img.Data); err != nil {
		return err
	}
	_, err := f.WriteAt(img.Data, int64(img.ID)*PageSize)
	return err
}
