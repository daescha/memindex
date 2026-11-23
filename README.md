# memindex

A static, compressed, sorted string index for Go with exact prefix counts and O(log n) offset paging.

Built for paged autocomplete over millions of fixed values, where each replica keeps its own copy in memory.

## Features

- Exact match total and jump-to-offset for any prefix, without walking the matches.
- Entries sorted by normalized key, then value; duplicate keys allowed.
- Front-coded blocks of 256 entries, each zstd-compressed.
- Parallel build: entries are split by first key byte and each part sorts on its own.
- `LoadFile` reads a file in parallel, twice, to size its buffers exactly.
- `MarshalBinary` / `UnmarshalBinary`; unmarshal keeps a reference to the input, so the data can be memory-mapped.
- Pure Go; depends only on `klauspost/compress` and `golang.org/x/text`.

## Usage

```go
b := memindex.Builder{Normalize: memindex.Fold, Workers: 4}
for _, v := range values {
	b.Add([]byte(v))
}
x := b.Build()

page, total, err := x.Search("mül", 40, 20)
```

`Fold` lowercases, strips accents and ASCII punctuation, and transliterates like glibc `ASCII//TRANSLIT`.
Pass any `func(dst, src []byte) []byte` as a normalizer, or nil to use values as keys.

## How it works

| Step | Cost |
|---|---|
| Binary search over the first key of each block | O(log(n/256)) block decodes skipped; head keys are stored uncompressed |
| Decode one block, scan to the boundary | at most 256 entries |
| Total for a prefix | two searches: first key ≥ prefix, first key past the prefix |
| Offset | block index by position, then scan within one block |

## Benchmarks

1M synthetic names (3 to 6 syllables), `Fold` normalizer, 8 threads, page of 20.

| Benchmark | Time | Memory | Allocs |
|---|---|---|---|
| Search | 22 µs | 498 B | 23 |
| Search at offset 5000 | 26 µs | 410 B | 14 |
| Search, 8 goroutines | 8 µs | 497 B | 23 |
| LoadFile | 258 ms | 75 MB | 5.9k |

The compressed index holds 2.7 bytes per entry on this data set.
Most remaining allocations are the 20 result strings.

## Comparison

| Library | Exact prefix count | Offset seek | Values |
|---|---|---|---|
| memindex | O(log n) | O(log n) | any bytes, duplicates allowed |
| blevesearch/vellum (FST) | linear | linear | uint64 |
| plar/go-adaptive-radix-tree | linear | linear | any, unique keys |
| cockroachdb/pebble | linear | linear | any bytes |

Measured against vellum v1.2.1 on the same 1M names (`bench/`), with vellum storing key, value and a duplicate counter per FST key and the position as output:

| | memindex | vellum |
|---|---|---|
| Memory per entry | 2.7 B | 13.2 B |
| Build | 0.53 s | 2.6 s |
| Search, offset 0 | 22 µs | 19 µs |
| Search, narrow 9-char prefix | 14 µs | 32 µs |
| Search, offset 5000 | 28 µs | 2.8 ms |
| Allocations per search | 23 | 169 |

## License

Apache-2.0
