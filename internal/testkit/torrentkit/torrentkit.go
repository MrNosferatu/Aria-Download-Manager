// Package torrentkit makes small real torrents for tests.
package torrentkit

import (
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
)

// Bencode a value of ints, strings, []byte, lists and string-keyed maps.
func Bencode(v any) []byte {
	var b strings.Builder
	encode(&b, v)
	return []byte(b.String())
}

func encode(b *strings.Builder, v any) {
	switch x := v.(type) {
	case int:
		fmt.Fprintf(b, "i%de", x)
	case int64:
		fmt.Fprintf(b, "i%de", x)
	case string:
		fmt.Fprintf(b, "%d:%s", len(x), x)
	case []byte:
		fmt.Fprintf(b, "%d:", len(x))
		b.Write(x)
	case []any:
		b.WriteByte('l')
		for _, e := range x {
			encode(b, e)
		}
		b.WriteByte('e')
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteByte('d')
		for _, k := range keys {
			encode(b, k)
			encode(b, x[k])
		}
		b.WriteByte('e')
	default:
		panic(fmt.Sprintf("bencode: %T", v))
	}
}

// Piece is the piece length of the torrents made here.
const Piece = 16 * 1024

// File of a torrent.
type File struct {
	Path string
	Data []byte
}

// Make a v1 multi-file torrent over files: the torrent and its info hash.
func Make(name string, files ...File) ([]byte, string) {
	var blob []byte
	list := []any{}
	for _, f := range files {
		blob = append(blob, f.Data...)
		list = append(list, map[string]any{"length": len(f.Data), "path": []any{f.Path}})
	}
	var pieces []byte
	for i := 0; i < len(blob); i += Piece {
		sum := sha1.Sum(blob[i:min(i+Piece, len(blob))])
		pieces = append(pieces, sum[:]...)
	}
	info := map[string]any{"name": name, "piece length": Piece, "pieces": pieces, "files": list}
	sum := sha1.Sum(Bencode(info))
	return Bencode(map[string]any{"announce": "http://127.0.0.1:9/announce", "info": info}), hex.EncodeToString(sum[:])
}
