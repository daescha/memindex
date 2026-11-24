package bench

import (
	"fmt"
	"testing"

	"github.com/daescha/memindex"
)

func BenchmarkOptions(b *testing.B) {
	for _, o := range []memindex.Options{
		{NoLastKeys: true},
		{},
		{BlockSize: 64, NoLastKeys: true},
		{BlockSize: 64},
		{Compression: memindex.None, BlockSize: 64},
		{Compression: memindex.ZstdBest},
	} {
		o.Normalize, o.Workers = memindex.Fold, 8
		bl := memindex.Builder{Options: o}
		for _, n := range names() {
			bl.Add([]byte(n))
		}
		x := bl.Build()
		name := fmt.Sprintf("bs=%d/last=%t/c=%d", map[bool]int{true: 256, false: o.BlockSize}[o.BlockSize == 0], !o.NoLastKeys, o.Compression)
		for _, q := range []struct {
			name     string
			prefixes []string
			offset   int
		}{{"broad", prefixes, 0}, {"narrow", narrow(), 0}, {"deep", prefixes, 5000}} {
			b.Run(name+"/q="+q.name, func(b *testing.B) {
				for i := 0; b.Loop(); i++ {
					_, _, _ = x.Search(q.prefixes[i%len(q.prefixes)], q.offset, 20)
				}
				b.ReportMetric(float64(x.Size())/float64(x.Len()), "bytes/entry")
			})
		}
	}
}
