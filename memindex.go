// Package memindex is a static, compressed, sorted string index with exact prefix counts and offset paging.
package memindex

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// DefaultBlockSize is the number of entries per block when Options.BlockSize is zero.
const DefaultBlockSize = 256

// Compression selects the zstd level for blocks, or None to store them raw.
type Compression int

// Compression levels, fastest first.
const (
	ZstdFastest Compression = iota
	ZstdDefault
	ZstdBetter
	ZstdBest
	None
)

const (
	flagRaw = 1 << iota
	flagLastKeys
)

var decoder, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(0))

// Normalizer appends the search key for src to dst and returns it.
type Normalizer func(dst, src []byte) []byte

type block struct{ off, first int }

// Index holds entries sorted by key then value in front-coded, optionally zstd-compressed blocks; safe for concurrent reads.
type Index struct {
	// Normalize maps query prefixes to keys; it must match the one used to build the index.
	Normalize Normalizer
	data      []byte
	blocks    []block
	n         int
	flags     uint64
}

// Len returns the number of entries.
func (x *Index) Len() int { return x.n }

// Size returns the approximate memory held by the index in bytes.
func (x *Index) Size() int { return len(x.data) + len(x.blocks)*16 }

// Prefix returns the half-open position range [lo, hi) of entries whose key starts with the normalized prefix.
func (x *Index) Prefix(prefix []byte) (lo, hi int, err error) {
	lo, hi, c, err := x.prefix(prefix)
	release(c)
	return lo, hi, err
}

func (x *Index) prefix(prefix []byte) (lo, hi int, c *Cursor, err error) {
	if x.Normalize != nil {
		prefix = x.Normalize(nil, prefix)
	}
	if lo, c, err = x.search(func(k []byte) bool { return bytes.Compare(k, prefix) >= 0 }); err != nil {
		return 0, 0, nil, err
	}
	past := func(k []byte) bool { return !bytes.HasPrefix(k, prefix) && bytes.Compare(k, prefix) > 0 }
	b := x.headBlock(past)
	switch {
	case c != nil && b-1 == c.b:
		return lo, x.scanHeld(*c, lo, past), c, nil
	case b > 0 && x.flags&flagLastKeys != 0 && !past(x.lastKey(b-1)):
		return lo, x.blocks[b-1].first + x.blockLen(b-1), c, nil
	}
	hi, h, err := x.searchBlock(b, past)
	release(h)
	return lo, hi, c, err
}

// scanHeld walks a copy of a held cursor to the first key matching pred; it stops at the block end, as data is shared.
func (x *Index) scanHeld(h Cursor, i int, pred func([]byte) bool) int {
	var buf [64]byte
	h.key = append(buf[:0], h.key...)
	for ; h.held || h.left > 0; i++ {
		if h.Next(); pred(h.key) {
			return i
		}
	}
	return i
}

func release(c *Cursor) {
	if c != nil {
		cursors.Put(c)
	}
}

// Search returns up to limit values after offset among the matches for prefix, plus the total match count.
func (x *Index) Search(prefix string, offset, limit int) (values []string, total int, err error) {
	lo, hi, c, err := x.prefix([]byte(prefix))
	if err != nil || lo == hi {
		release(c)
		return nil, hi - lo, err
	}
	start := lo + min(max(offset, 0), hi-lo)
	end := min(start+max(limit, 0), hi)
	values = make([]string, 0, end-start)
	if c != nil && start-lo <= c.left {
		c.skip = start - lo
	} else {
		release(c)
		c = x.pooled(start)
	}
	defer cursors.Put(c)
	for i := start; i < end && c.Next(); i++ {
		values = append(values, c.Value())
	}
	return values, hi - lo, c.Err()
}

var cursors = sync.Pool{New: func() any { return new(Cursor) }}

func (x *Index) pooled(i int) *Cursor {
	c := cursors.Get().(*Cursor)
	data := c.data[:0]
	if c.borrowed {
		data = nil
	}
	*c = Cursor{data: data, key: c.key[:0]}
	return x.seek(c, i)
}

// Cursor returns a cursor whose first Next moves to position i.
func (x *Index) Cursor(i int) *Cursor { return x.seek(new(Cursor), i) }

func (x *Index) seek(c *Cursor, i int) *Cursor {
	c.x, c.b = x, -1
	if i <= 0 || i >= x.n || len(x.blocks) == 0 {
		c.skip = max(i, 0)
		return c
	}
	c.b = sort.Search(len(x.blocks), func(b int) bool { return x.blocks[b].first > i }) - 1
	if c.data, c.err = x.block(c.b, c.data); c.err == nil {
		c.borrowed = x.flags&flagRaw != 0
		c.left = x.blockLen(c.b)
		for range i - x.blocks[c.b].first {
			c.Next()
		}
	}
	return c
}

func (x *Index) blockLen(b int) int {
	if b+1 < len(x.blocks) {
		return x.blocks[b+1].first - x.blocks[b].first
	}
	return x.n - x.blocks[b].first
}

func (x *Index) headKey(b int) []byte {
	off := x.blocks[b].off
	l, n := binary.Uvarint(x.data[off:])
	return x.data[off+n : off+n+int(l)]
}

func (x *Index) lastKey(b int) []byte {
	off := x.blocks[b].off
	l, n := binary.Uvarint(x.data[off:])
	off += n + int(l)
	l, n = binary.Uvarint(x.data[off:])
	return x.data[off+n : off+n+int(l)]
}

func (x *Index) block(b int, dst []byte) ([]byte, error) {
	off := x.blocks[b].off
	l, n := binary.Uvarint(x.data[off:])
	off += n + int(l)
	if x.flags&flagLastKeys != 0 {
		l, n = binary.Uvarint(x.data[off:])
		off += n + int(l)
	}
	l, n = binary.Uvarint(x.data[off:])
	if x.flags&flagRaw != 0 {
		return x.data[off+n : off+n+int(l)], nil
	}
	out, err := decoder.DecodeAll(x.data[off+n:off+n+int(l)], dst[:0])
	if err != nil {
		return nil, fmt.Errorf("memindex block %d: %w", b, err)
	}
	return out, nil
}

// search returns the first position whose key satisfies pred, which must hold for every later key too.
// search also returns a pooled cursor whose next entry is the found one, or nil when it ends on a block boundary.
func (x *Index) search(pred func([]byte) bool) (int, *Cursor, error) {
	return x.searchBlock(x.headBlock(pred), pred)
}

func (x *Index) headBlock(pred func([]byte) bool) int {
	return sort.Search(len(x.blocks), func(i int) bool { return pred(x.headKey(i)) })
}

func (x *Index) searchBlock(b int, pred func([]byte) bool) (int, *Cursor, error) {
	if b == 0 {
		return 0, nil, nil
	}
	c := x.pooled(x.blocks[b-1].first)
	i := x.blocks[b-1].first
	for end := i + x.blockLen(b-1); i < end && c.Next(); i++ {
		if pred(c.key) {
			c.held = true
			return i, c, nil
		}
	}
	err := c.Err()
	cursors.Put(c)
	return i, nil, err
}

// Cursor iterates entries in order; it is not safe for concurrent use.
type Cursor struct {
	x         *Index
	b, left   int
	skip      int
	held      bool
	borrowed  bool
	data      []byte
	off, voff int
	vtag      uint64
	key       []byte
	err       error
}

// Next advances to the next entry and reports whether one exists.
func (c *Cursor) Next() bool {
	if c.held {
		c.held = false
		if c.skip == 0 {
			return true
		}
		c.skip--
	}
	for c.skip > 0 {
		c.skip--
		if !c.Next() {
			return false
		}
	}
	if c.err != nil {
		return false
	}
	if c.left == 0 {
		if c.b+1 >= len(c.x.blocks) {
			return false
		}
		c.b++
		if c.data, c.err = c.x.block(c.b, c.data); c.err != nil {
			return false
		}
		c.borrowed = c.x.flags&flagRaw != 0
		c.off, c.left = 0, c.x.blockLen(c.b)
	}
	c.left--
	shared, n := binary.Uvarint(c.data[c.off:])
	c.off += n
	l, n := binary.Uvarint(c.data[c.off:])
	c.off += n
	c.key = append(c.key[:shared], c.data[c.off:c.off+int(l)]...)
	c.off += int(l)
	c.vtag, n = binary.Uvarint(c.data[c.off:])
	c.off += n
	if c.vtag >= 2 {
		c.voff = c.off
		c.off += int(c.vtag - 2)
	}
	return true
}

// Key returns the current key; it is valid until the next call to Next.
func (c *Cursor) Key() []byte { return c.key }

// Value returns the current display value.
func (c *Cursor) Value() string {
	switch c.vtag {
	case 0:
		return string(c.key)
	case 1:
		return string(rune(c.key[0]-'a'+'A')) + string(c.key[1:])
	}
	return string(c.data[c.voff : c.voff+int(c.vtag-2)])
}

// Err returns the first error met while decoding a block.
func (c *Cursor) Err() error { return c.err }

var magic = []byte("MIDX2")

// MarshalBinary encodes the index without its Normalizer.
func (x *Index) MarshalBinary() ([]byte, error) {
	out := append([]byte(nil), magic...)
	out = binary.AppendUvarint(out, x.flags)
	out = binary.AppendUvarint(out, uint64(x.n))
	out = binary.AppendUvarint(out, uint64(len(x.blocks)))
	for _, b := range x.blocks {
		out = binary.AppendUvarint(binary.AppendUvarint(out, uint64(b.off)), uint64(b.first))
	}
	return append(out, x.data...), nil
}

// UnmarshalBinary decodes an index and keeps a reference to data; it checks the header but trusts block contents.
func (x *Index) UnmarshalBinary(data []byte) error {
	if !bytes.HasPrefix(data, magic) {
		return errors.New("memindex: bad magic")
	}
	data = data[len(magic):]
	next := func() int {
		v, n := binary.Uvarint(data)
		if n <= 0 || v > 1<<48 {
			data = nil
			return 0
		}
		data = data[n:]
		return int(v)
	}
	x.flags = uint64(next())
	x.n = next()
	x.blocks = make([]block, min(next(), len(data)))
	for i := range x.blocks {
		x.blocks[i] = block{next(), next()}
	}
	if data == nil {
		return errors.New("memindex: truncated header")
	}
	for i, b := range x.blocks {
		if b.off >= len(data) || b.first >= x.n || i == 0 && b.first != 0 || i > 0 && (b.off <= x.blocks[i-1].off || b.first <= x.blocks[i-1].first) {
			return fmt.Errorf("memindex: bad block %d", i)
		}
	}
	if x.n > 0 && len(x.blocks) == 0 {
		return errors.New("memindex: no blocks")
	}
	x.data = data
	return nil
}
