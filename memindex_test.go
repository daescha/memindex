package memindex

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type pair struct{ key, value string }

func reference(values []string, n Normalizer) []pair {
	ref := make([]pair, len(values))
	for i, v := range values {
		ref[i] = pair{string(normalize(n, nil, []byte(v))), v}
	}
	slices.SortFunc(ref, func(a, b pair) int {
		if c := strings.Compare(a.key, b.key); c != 0 {
			return c
		}
		return strings.Compare(a.value, b.value)
	})
	return ref
}

func check(t *testing.T, x *Index, values []string, prefix string, offset, limit int) {
	t.Helper()
	p := string(normalize(x.Normalize, nil, []byte(prefix)))
	var want []string
	total := 0
	for _, r := range reference(values, x.Normalize) {
		if strings.HasPrefix(r.key, p) {
			if total >= offset && len(want) < limit {
				want = append(want, r.value)
			}
			total++
		}
	}
	got, gotTotal, err := x.Search(prefix, offset, limit)
	if err != nil || gotTotal != total || !slices.Equal(got, want) {
		t.Fatalf("Search(%q, %d, %d) = %q, %d, %v; want %q, %d", prefix, offset, limit, got, gotTotal, err, want, total)
	}
}

func words(r *rand.Rand, n int) []string {
	alpha := []string{"a", "b", "c", "é", "ß", "A", "B", "Ø", "-", "1"}
	out := make([]string, n)
	for i := range out {
		var sb strings.Builder
		for range 1 + r.IntN(6) {
			sb.WriteString(alpha[r.IntN(len(alpha))])
		}
		out[i] = sb.String()
	}
	return out
}

func TestSearchMatchesLinearScan(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	values := words(r, 5000)
	b := Builder{Normalize: Fold, Workers: 4}
	for _, v := range values {
		b.Add([]byte(v))
	}
	x := b.Build()
	if x.Len() != len(values) {
		t.Fatalf("Len = %d, want %d", x.Len(), len(values))
	}
	for _, p := range []string{"", "a", "ab", "ss", "SS", "é", "o", "zzz", "1"} {
		for _, off := range []int{0, 1, 255, 256, 257, 4999, 9999} {
			check(t, x, values, p, off, 20)
		}
	}
}

func TestOptions(t *testing.T) {
	values := words(rand.New(rand.NewPCG(9, 10)), 3000)
	for _, o := range []Options{
		{BlockSize: 1, NoLastKeys: true}, {BlockSize: 7}, {Compression: None, NoLastKeys: true}, {Compression: None, BlockSize: 64},
		{Compression: ZstdDefault, NoLastKeys: true}, {Compression: ZstdBetter}, {Compression: ZstdBest, BlockSize: 1024},
	} {
		t.Run(fmt.Sprintf("%+v", o), func(t *testing.T) {
			o.Normalize = Fold
			b := Builder{Options: o}
			for _, v := range values {
				b.Add([]byte(v))
			}
			data, err := b.Build().MarshalBinary()
			if err != nil {
				t.Fatal(err)
			}
			x := &Index{Normalize: Fold}
			if err := x.UnmarshalBinary(data); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{"", "a", "ab", "ss", "o", "zzz", "b-"} {
				for _, off := range []int{0, 1, 63, 64, 1500} {
					check(t, x, values, p, off, 20)
				}
			}
		})
	}
}

func FuzzSearch(f *testing.F) {
	f.Add(uint64(1), "a", 0, 20)
	f.Fuzz(func(t *testing.T, seed uint64, prefix string, offset, limit int) {
		r := rand.New(rand.NewPCG(seed, seed))
		values := words(r, 1+r.IntN(2000))
		b := Builder{Normalize: Fold, BlockSize: 1 + r.IntN(300), NoLastKeys: r.IntN(2) == 0, Compression: Compression(r.IntN(2) * int(None))}
		for _, v := range values {
			b.Add([]byte(v))
		}
		check(t, b.Build(), values, prefix, max(offset, 0), max(limit%500, 0))
	})
}

func FuzzUnmarshal(f *testing.F) {
	var b Builder
	for i := range 600 {
		b.Add(fmt.Appendf(nil, "k%04d", i))
	}
	data, _ := b.Build().MarshalBinary()
	f.Add(data)
	f.Fuzz(func(t *testing.T, data []byte) {
		var x Index
		if x.UnmarshalBinary(data) == nil && x.Len() < 0 {
			t.Fatal("negative length")
		}
	})
}

func TestNilNormalizerKeepsKeys(t *testing.T) {
	values := []string{"Beta", "alpha", "beta", "alp"}
	var b Builder
	for _, v := range values {
		b.Add([]byte(v))
	}
	check(t, b.Build(), values, "alp", 0, 10)
}

func TestMarshalRoundTrip(t *testing.T) {
	values := words(rand.New(rand.NewPCG(3, 4)), 3000)
	b := Builder{Normalize: Fold}
	for _, v := range values {
		b.Add([]byte(v))
	}
	data, err := b.Build().MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	y := Index{Normalize: Fold}
	if err := y.UnmarshalBinary(data); err != nil {
		t.Fatal(err)
	}
	check(t, &y, values, "b", 10, 50)
	if err := y.UnmarshalBinary([]byte("nope")); err == nil {
		t.Fatal("bad magic accepted")
	}
}

func TestCorruptBlockReturnsError(t *testing.T) {
	var b Builder
	for i := range 1000 {
		b.Add(fmt.Appendf(nil, "k%04d", i))
	}
	x := b.Build()
	x.data = bytes.Repeat([]byte{1}, len(x.data))
	if _, _, err := x.Search("k05", 0, 10); err == nil {
		t.Fatal("corrupt block not reported")
	}
}

func TestLoadFileMatchesBuilder(t *testing.T) {
	values := words(rand.New(rand.NewPCG(5, 6)), 4000)
	path := filepath.Join(t.TempDir(), "in.txt")
	if err := os.WriteFile(path, []byte("\n  "+strings.Join(values, "\n")+"\nhas space\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	last := map[int]int64{}
	x, skipped, err := LoadFile(path, LoadOptions{
		Normalize: Fold, Workers: 2,
		Keep: func(l []byte) bool { return !bytes.ContainsAny(l, " \t") },
		Progress: func(pass int, read, _ int64) {
			mu.Lock()
			defer mu.Unlock()
			last[pass] = max(last[pass], read)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if x.Len() != len(values) || skipped != 1 {
		t.Fatalf("Len = %d, skipped = %d; want %d, 1", x.Len(), skipped, len(values))
	}
	info, _ := os.Stat(path)
	if last[1] < info.Size() || last[2] < info.Size() {
		t.Fatalf("progress = %v, want both passes to reach %d", last, info.Size())
	}
	check(t, x, values, "a", 7, 30)
}

var benchIndex = sync.OnceValue(func() *Index {
	r := rand.New(rand.NewPCG(7, 8))
	syll := []string{"an", "ber", "chen", "de", "el", "fi", "gar", "hof", "in", "jo", "ka", "ler", "man", "ner", "or", "sch", "ter", "u", "wal", "zi"}
	b := Builder{Normalize: Fold, Workers: 8}
	for range 1_000_000 {
		var sb strings.Builder
		for range 3 + r.IntN(4) {
			sb.WriteString(syll[r.IntN(len(syll))])
		}
		b.Add([]byte(strings.ToUpper(sb.String()[:1]) + sb.String()[1:]))
	}
	return b.Build()
})

var benchPrefixes = []string{"a", "be", "sch", "mann", "kaler", "zi", "o", "terhof", "deel", "wal"}

func BenchmarkSearch(b *testing.B) {
	x := benchIndex()
	for i := 0; b.Loop(); i++ {
		if _, _, err := x.Search(benchPrefixes[i%len(benchPrefixes)], 0, 20); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(x.Size())/float64(x.Len()), "bytes/entry")
}

func BenchmarkSearchDeepOffset(b *testing.B) {
	x := benchIndex()
	for i := 0; b.Loop(); i++ {
		if _, _, err := x.Search(benchPrefixes[i%len(benchPrefixes)], 5000, 20); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSearchParallel(b *testing.B) {
	x := benchIndex()
	b.RunParallel(func(pb *testing.PB) {
		for i := 0; pb.Next(); i++ {
			if _, _, err := x.Search(benchPrefixes[i%len(benchPrefixes)], 0, 20); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkLoadFile(b *testing.B) {
	path := filepath.Join(b.TempDir(), "in.txt")
	var buf bytes.Buffer
	for c := benchIndex().Cursor(0); c.Next(); {
		buf.WriteString(c.Value() + "\n")
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if _, _, err := LoadFile(path, LoadOptions{Normalize: Fold, Workers: 8}); err != nil {
			b.Fatal(err)
		}
	}
}
