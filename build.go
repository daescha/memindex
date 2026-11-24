package memindex

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/klauspost/compress/zstd"
)

// Options configures how an index is built.
type Options struct {
	Normalize Normalizer
	Workers   int
	// BlockSize trades memory for speed: smaller blocks decode faster and compress worse.
	BlockSize   int
	Compression Compression
	// NoLastKeys drops each block's stored last key, which lets a range end on a block boundary skip a decode.
	NoLastKeys bool
}

// Builder collects entries for Build; the zero value is ready to use.
type Builder struct {
	Options
	arenas [256][]byte
	lines  [256]int
	key    []byte
}

// Add adds text as value under its normalized key.
func (b *Builder) Add(text []byte) {
	b.key = normalize(b.Normalize, b.key[:0], text)
	b.AddPair(b.key, text)
}

// AddPair adds value under key as given, without normalizing.
func (b *Builder) AddPair(key, value []byte) {
	k := bucket(key)
	b.arenas[k] = appendRecord(b.arenas[k], key, value)
	b.lines[k]++
}

// Build sorts the entries into an index and resets the Builder.
func (b *Builder) Build() *Index {
	x := build(&b.arenas, b.lines, b.Options)
	*b = Builder{Options: b.Options}
	return x
}

// LoadOptions configures LoadFile; Keep filters lines when set.
type LoadOptions struct {
	Options
	Keep func(line []byte) bool
	// Progress receives the pass (1 or 2), the bytes read in that pass and the file size, about every 4 MiB.
	Progress func(pass int, read, size int64)
}

// LoadFile builds an index from a file of one value per line, reading it in parallel twice to size the buffers exactly.
func LoadFile(path string, o LoadOptions) (x *Index, skipped int, err error) {
	type scan struct {
		pos, lines [256]int
		skipped    int
		key, rec   []byte
	}
	scans := make([]scan, runtime.GOMAXPROCS(0))
	keep := func(w int, text []byte) bool {
		if o.Keep == nil || o.Keep(text) {
			return true
		}
		scans[w].skipped++
		return false
	}
	err = readLines(path, len(scans), progress(o.Progress, 1), func(w int, text []byte) {
		if !keep(w, text) {
			return
		}
		s := &scans[w]
		s.key = normalize(o.Normalize, s.key[:0], text)
		b := bucket(s.key)
		s.rec = appendRecord(s.rec[:0], s.key, text)
		s.pos[b], s.lines[b] = s.pos[b]+len(s.rec), s.lines[b]+1
	})
	if err != nil {
		return nil, 0, err
	}
	var arenas [256][]byte
	var lines [256]int
	for b := range arenas {
		size := 0
		for w := range scans {
			s := &scans[w]
			s.pos[b], size, lines[b] = size, size+s.pos[b], lines[b]+s.lines[b]
		}
		arenas[b] = make([]byte, size)
	}
	for w := range scans {
		skipped, scans[w].skipped = skipped+scans[w].skipped, 0
	}
	err = readLines(path, len(scans), progress(o.Progress, 2), func(w int, text []byte) {
		if o.Keep != nil && !o.Keep(text) {
			return
		}
		s := &scans[w]
		s.key = normalize(o.Normalize, s.key[:0], text)
		b := bucket(s.key)
		s.pos[b] += len(appendRecord(arenas[b][s.pos[b]:s.pos[b]], s.key, text))
	})
	if err != nil {
		return nil, 0, err
	}
	return build(&arenas, lines, o.Options), skipped, nil
}

func progress(f func(pass int, read, size int64), pass int) func(read, size int64) {
	if f == nil {
		return nil
	}
	return func(read, size int64) { f(pass, read, size) }
}

func normalize(n Normalizer, dst, src []byte) []byte {
	if n == nil {
		return append(dst, src...)
	}
	return n(dst, src)
}

func bucket(key []byte) int {
	if len(key) == 0 {
		return 0
	}
	return int(key[0])
}

func appendRecord(dst, key, value []byte) []byte {
	var vlen int
	if !bytes.Equal(key, value) {
		vlen = len(value)
	}
	dst = binary.AppendUvarint(dst, uint64(len(key)))
	dst = binary.AppendUvarint(dst, uint64(vlen))
	dst = append(dst, key...)
	return append(dst, value[:vlen]...)
}

var encoders [None]func() *zstd.Encoder

func init() {
	for c, l := range []zstd.EncoderLevel{zstd.SpeedFastest, zstd.SpeedDefault, zstd.SpeedBetterCompression, zstd.SpeedBestCompression} {
		encoders[c] = sync.OnceValue(func() *zstd.Encoder {
			e, _ := zstd.NewWriter(nil, zstd.WithEncoderCRC(false), zstd.WithEncoderLevel(l))
			return e
		})
	}
}

func build(arenas *[256][]byte, lines [256]int, o Options) *Index {
	w := writer{size: o.BlockSize, last: !o.NoLastKeys}
	if w.size <= 0 {
		w.size = DefaultBlockSize
	}
	var flags uint64
	if !o.NoLastKeys {
		flags |= flagLastKeys
	}
	if o.Compression >= None {
		flags |= flagRaw
	} else {
		w.enc = encoders[max(o.Compression, 0)]()
	}
	workers := o.Workers
	var parts [256]*Index
	var wg sync.WaitGroup
	sem := make(chan struct{}, max(workers, 1))
	for b := range arenas {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			parts[b] = buildPart(arenas[b], lines[b], w)
			arenas[b] = nil
		})
	}
	wg.Wait()
	x := &Index{Normalize: o.Normalize, flags: flags}
	for _, p := range parts {
		for _, bl := range p.blocks {
			x.blocks = append(x.blocks, block{bl.off + len(x.data), bl.first + x.n})
		}
		x.data, x.n = append(x.data, p.data...), x.n+p.n
	}
	x.data = bytes.Clone(x.data)
	return x
}

type entry struct {
	off        uint64
	klen, vlen uint32
}

func (e entry) key(arena []byte) []byte { return arena[e.off : e.off+uint64(e.klen)] }

func (e entry) value(arena []byte) []byte {
	k := e.off + uint64(e.klen)
	if e.vlen == 0 {
		return arena[e.off:k]
	}
	return arena[k : k+uint64(e.vlen)]
}

func buildPart(arena []byte, lines int, w writer) *Index {
	ents := make([]entry, 0, lines)
	for off := 0; off < len(arena); {
		klen, n := binary.Uvarint(arena[off:])
		off += n
		vlen, n := binary.Uvarint(arena[off:])
		off += n
		ents = append(ents, entry{off: uint64(off), klen: uint32(klen), vlen: uint32(vlen)})
		off += int(klen + vlen)
	}
	slices.SortFunc(ents, func(a, b entry) int {
		if c := bytes.Compare(a.key(arena), b.key(arena)); c != 0 {
			return c
		}
		return bytes.Compare(a.value(arena), b.value(arena))
	})
	for _, e := range ents {
		w.add(e.key(arena), e.value(arena))
	}
	w.flush()
	return &Index{data: w.data, blocks: w.blocks, n: w.n}
}

type writer struct {
	size            int
	last            bool
	enc             *zstd.Encoder
	data            []byte
	blocks          []block
	n, start        int
	prev, head, raw []byte
}

func (w *writer) add(key, value []byte) {
	shared := 0
	if w.n-w.start == w.size || w.n == 0 {
		w.flush()
		w.head, w.start = append(w.head[:0], key...), w.n
	} else {
		for shared < min(len(key), len(w.prev)) && key[shared] == w.prev[shared] {
			shared++
		}
	}
	w.raw = binary.AppendUvarint(w.raw, uint64(shared))
	w.raw = binary.AppendUvarint(w.raw, uint64(len(key)-shared))
	w.raw = append(w.raw, key[shared:]...)
	switch {
	case bytes.Equal(key, value):
		w.raw = append(w.raw, 0)
	case len(key) > 0 && key[0] >= 'a' && key[0] <= 'z' && len(value) == len(key) && value[0] == key[0]-'a'+'A' && bytes.Equal(key[1:], value[1:]):
		w.raw = append(w.raw, 1)
	default:
		w.raw = binary.AppendUvarint(w.raw, uint64(len(value))+2)
		w.raw = append(w.raw, value...)
	}
	w.prev = append(w.prev[:0], key...)
	w.n++
}

func (w *writer) flush() {
	if len(w.raw) == 0 {
		return
	}
	w.blocks = append(w.blocks, block{len(w.data), w.start})
	w.data = binary.AppendUvarint(w.data, uint64(len(w.head)))
	w.data = append(w.data, w.head...)
	if w.last {
		w.data = binary.AppendUvarint(w.data, uint64(len(w.prev)))
		w.data = append(w.data, w.prev...)
	}
	frame := w.raw
	if w.enc != nil {
		frame = w.enc.EncodeAll(w.raw, nil)
	}
	w.data = binary.AppendUvarint(w.data, uint64(len(frame)))
	w.data = append(w.data, frame...)
	w.raw = w.raw[:0]
}

// readLines splits the file at line boundaries into up to workers parts and yields each trimmed non-empty line.
func readLines(path string, workers int, report func(read, size int64), yield func(worker int, line []byte)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	workers = int(max(1, min(int64(workers), size)))
	bounds := []int64{0}
	for w := 1; w < workers; w++ {
		pos := max(size*int64(w)/int64(workers), bounds[len(bounds)-1])
		line, err := bufio.NewReader(io.NewSectionReader(f, pos, size-pos)).ReadBytes('\n')
		if err != nil && err != io.EOF {
			return err
		}
		bounds = append(bounds, pos+int64(len(line)))
	}
	bounds = append(bounds, size)
	errs := make([]error, workers)
	var read atomic.Int64
	var wg sync.WaitGroup
	for w := range workers {
		wg.Go(func() {
			s := bufio.NewScanner(io.NewSectionReader(f, bounds[w], bounds[w+1]-bounds[w]))
			var pending int64
			for s.Scan() {
				if line := bytes.TrimSpace(s.Bytes()); len(line) > 0 {
					yield(w, line)
				}
				if pending += int64(len(s.Bytes())) + 1; pending >= 4<<20 && report != nil {
					report(read.Add(pending), size)
					pending = 0
				}
			}
			if report != nil {
				report(read.Add(pending), size)
			}
			errs[w] = s.Err()
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}
