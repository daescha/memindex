package memindex_test

import (
	"fmt"

	"github.com/daescha/memindex"
)

func Example() {
	b := memindex.Builder{Normalize: memindex.Fold}
	for _, v := range []string{"Müller", "Mueller", "Muller", "Meier", "Mustermann"} {
		b.Add([]byte(v))
	}
	x := b.Build()
	page, total, err := x.Search("mül", 0, 2)
	fmt.Println(page, total, err)
	// Output: [Muller Müller] 2 <nil>
}

func ExampleIndex_Prefix() {
	b := memindex.Builder{}
	for _, v := range []string{"apple", "apricot", "banana"} {
		b.Add([]byte(v))
	}
	x := b.Build()
	lo, hi, _ := x.Prefix([]byte("ap"))
	for c := x.Cursor(lo); lo < hi && c.Next(); lo++ {
		fmt.Print(string(c.Key()), " ")
	}
	// Output: apple apricot
}
