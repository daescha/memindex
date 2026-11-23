package memindex

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

func FuzzSearch(f *testing.F) {
	f.Add(uint64(1), "a", 0, 20)
	f.Fuzz(func(t *testing.T, seed uint64, prefix string, offset, limit int) {
		r := rand.New(rand.NewPCG(seed, seed))
		values := words(r, 1+r.IntN(2000))
		b := Builder{Normalize: Fold}
		for _, v := range values {
			b.Add([]byte(v))
		}
		check(t, b.Build(), values, prefix, max(offset, 0), max(limit%500, 0))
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
	if err := os.WriteFile(path, []byte("\n  "+strings.Join(values, "\n")+"\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	x, err := LoadFile(path, Fold, 2)
	if err != nil {
		t.Fatal(err)
	}
	if x.Len() != len(values) {
		t.Fatalf("Len = %d, want %d", x.Len(), len(values))
	}
	check(t, x, values, "a", 7, 30)
}

func BenchmarkSearch(b *testing.B) {
	r := rand.New(rand.NewPCG(7, 8))
	var bl Builder
	for range 1_000_000 {
		bl.Add(fmt.Appendf(nil, "%x", r.Uint64()))
	}
	x := bl.Build()
	b.ReportMetric(float64(x.Size())/float64(x.Len()), "bytes/entry")
	b.ResetTimer()
	for i := 0; b.Loop(); i++ {
		if _, _, err := x.Search(fmt.Sprintf("%x", i%4096), 0, 20); err != nil {
			b.Fatal(err)
		}
	}
}
