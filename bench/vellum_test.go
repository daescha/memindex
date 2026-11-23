package bench

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/blevesearch/vellum"
	"github.com/daescha/memindex"
)

var names = sync.OnceValue(func() []string {
	r := rand.New(rand.NewPCG(7, 8))
	syll := []string{"an", "ber", "chen", "de", "el", "fi", "gar", "hof", "in", "jo", "ka", "ler", "man", "ner", "or", "sch", "ter", "u", "wal", "zi"}
	out := make([]string, 1_000_000)
	for i := range out {
		var sb strings.Builder
		for range 3 + r.IntN(4) {
			sb.WriteString(syll[r.IntN(len(syll))])
		}
		out[i] = strings.ToUpper(sb.String()[:1]) + sb.String()[1:]
	}
	return out
})

var prefixes = []string{"a", "be", "sch", "mann", "kaler", "zi", "o", "terhof", "deel", "wal"}

func buildMemindex() *memindex.Index {
	b := memindex.Builder{Options: memindex.Options{Normalize: memindex.Fold, Workers: 8}}
	for _, n := range names() {
		b.Add([]byte(n))
	}
	return b.Build()
}

type fstIndex struct {
	fst  *vellum.FST
	n    int
	size int
}

func buildVellum() *fstIndex {
	keys := make([][]byte, 0, len(names()))
	for _, n := range names() {
		k := append(memindex.Fold(nil, []byte(n)), 0)
		keys = append(keys, append(k, n...))
	}
	slices.SortFunc(keys, bytes.Compare)
	dup := uint32(0)
	for i := range keys {
		if i > 0 && bytes.Equal(keys[i-1][:len(keys[i-1])-5], keys[i]) {
			dup++
		} else {
			dup = 0
		}
		keys[i] = binary.BigEndian.AppendUint32(append(keys[i], 0), dup)
	}
	var buf bytes.Buffer
	b, err := vellum.New(&buf, nil)
	if err != nil {
		panic(err)
	}
	for i, k := range keys {
		if err := b.Insert(k, uint64(i)); err != nil {
			panic(err)
		}
	}
	if err := b.Close(); err != nil {
		panic(err)
	}
	f, err := vellum.Load(buf.Bytes())
	if err != nil {
		panic(err)
	}
	return &fstIndex{fst: f, n: len(keys), size: buf.Len()}
}

func (x *fstIndex) position(key []byte) int {
	it, err := x.fst.Iterator(key, nil)
	if errors.Is(err, vellum.ErrIteratorDone) {
		return x.n
	}
	_, v := it.Current()
	return int(v)
}

func (x *fstIndex) search(prefix string, offset, limit int) ([]string, int) {
	p := memindex.Fold(nil, []byte(prefix))
	lo, hi := x.position(p), x.position(append(p, 0xff))
	if lo == hi {
		return nil, 0
	}
	it, err := x.fst.Iterator(p, append(p, 0xff))
	for range offset {
		if err != nil {
			return nil, hi - lo
		}
		err = it.Next()
	}
	out := make([]string, 0, limit)
	for ; err == nil && len(out) < limit; err = it.Next() {
		k, _ := it.Current()
		out = append(out, string(k[bytes.IndexByte(k, 0)+1:len(k)-5]))
	}
	return out, hi - lo
}

var (
	mi = sync.OnceValue(buildMemindex)
	vl = sync.OnceValue(buildVellum)
)

func TestSameResults(t *testing.T) {
	for _, p := range prefixes {
		for _, off := range []int{0, 5000} {
			a, at, err := mi().Search(p, off, 20)
			b, bt := vl().search(p, off, 20)
			if err != nil || at != bt || !slices.Equal(a, b) {
				t.Fatalf("%q@%d: memindex %d %q, vellum %d %q", p, off, at, a, bt, b)
			}
		}
	}
}

func BenchmarkBuild(b *testing.B) {
	names()
	b.Run("impl=memindex", func(b *testing.B) {
		for b.Loop() {
			buildMemindex()
		}
	})
	b.Run("impl=vellum", func(b *testing.B) {
		for b.Loop() {
			buildVellum()
		}
	})
}

var narrow = sync.OnceValue(func() []string {
	out := make([]string, 0, 64)
	for i := 0; len(out) < cap(out); i += 15_013 {
		out = append(out, names()[i][:min(9, len(names()[i]))])
	}
	return out
})

func BenchmarkSearchNarrow(b *testing.B) {
	b.Run("impl=memindex", func(b *testing.B) {
		x, p := mi(), narrow()
		for i := 0; b.Loop(); i++ {
			x.Search(p[i%len(p)], 0, 20)
		}
	})
	b.Run("impl=vellum", func(b *testing.B) {
		x, p := vl(), narrow()
		for i := 0; b.Loop(); i++ {
			x.search(p[i%len(p)], 0, 20)
		}
	})
}

func BenchmarkSearch(b *testing.B) {
	for _, off := range []int{0, 5000} {
		b.Run("impl=memindex/offset="+map[int]string{0: "0", 5000: "5000"}[off], func(b *testing.B) {
			x := mi()
			for i := 0; b.Loop(); i++ {
				x.Search(prefixes[i%len(prefixes)], off, 20)
			}
			b.ReportMetric(float64(x.Size())/float64(x.Len()), "bytes/entry")
		})
		b.Run("impl=vellum/offset="+map[int]string{0: "0", 5000: "5000"}[off], func(b *testing.B) {
			x := vl()
			for i := 0; b.Loop(); i++ {
				x.search(prefixes[i%len(prefixes)], off, 20)
			}
			b.ReportMetric(float64(x.size)/float64(x.n), "bytes/entry")
		})
	}
}
