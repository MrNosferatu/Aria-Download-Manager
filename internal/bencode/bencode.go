// Package bencode reads (and scans) bencoded data: enough for .torrent files.
package bencode

import (
	"errors"
	"strconv"
)

// ErrBad is a malformed value.
var ErrBad = errors.New("bad bencode")

// Decode reads the value at data[at:]: int64, string (bytes), []any or
// map[string]any. It returns the value and the index just past it.
func Decode(data []byte, at int) (any, int, error) {
	if at >= len(data) {
		return nil, at, ErrBad
	}
	switch data[at] {
	case 'i':
		end := indexFrom(data, 'e', at)
		if end < 0 {
			return nil, at, ErrBad
		}
		n, err := strconv.ParseInt(string(data[at+1:end]), 10, 64)
		if err != nil {
			return nil, at, ErrBad
		}
		return n, end + 1, nil
	case 'l':
		at++
		out := []any{}
		for {
			if at >= len(data) {
				return nil, at, ErrBad
			}
			if data[at] == 'e' {
				return out, at + 1, nil
			}
			item, next, err := Decode(data, at)
			if err != nil {
				return nil, at, err
			}
			out = append(out, item)
			at = next
		}
	case 'd':
		at++
		out := map[string]any{}
		for {
			if at >= len(data) {
				return nil, at, ErrBad
			}
			if data[at] == 'e' {
				return out, at + 1, nil
			}
			key, next, err := Decode(data, at)
			if err != nil {
				return nil, at, err
			}
			value, next2, err := Decode(data, next)
			if err != nil {
				return nil, at, err
			}
			switch k := key.(type) {
			case string:
				out[k] = value
			default:
				out[strconv.FormatInt(toInt(k), 10)] = value
			}
			at = next2
		}
	}
	colon := indexFrom(data, ':', at)
	if colon < 0 {
		return nil, at, ErrBad
	}
	length, err := strconv.Atoi(string(data[at:colon]))
	if err != nil || length < 0 {
		return nil, at, ErrBad
	}
	start := colon + 1
	end := start + length
	if end > len(data) {
		end = len(data)
	}
	return string(data[start:end]), start + length, nil
}

func toInt(v any) int64 {
	if n, ok := v.(int64); ok {
		return n
	}
	return 0
}

func indexFrom(data []byte, c byte, at int) int {
	for i := at; i < len(data); i++ {
		if data[i] == c {
			return i
		}
	}
	return -1
}

// File is one file of a torrent.
type File struct {
	Name string
	Size int64
}

// TorrentFiles lists a .torrent's files, or nil if it cannot be read.
func TorrentFiles(payload []byte) []File {
	meta, _, err := Decode(payload, 0)
	if err != nil {
		return nil
	}
	m, ok := meta.(map[string]any)
	if !ok {
		return nil
	}
	info, ok := m["info"].(map[string]any)
	if !ok {
		return nil
	}
	name, _ := info["name"].(string)
	name = validUTF8(name)
	files, _ := info["files"].([]any)
	if len(files) == 0 {
		return []File{{name, toInt(info["length"])}}
	}
	out := []File{}
	for _, e := range files {
		em, ok := e.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := em["path"].([]any)
		if !ok {
			continue
		}
		joined := ""
		bad := false
		for i, p := range parts {
			s, ok := p.(string)
			if !ok {
				bad = true
				break
			}
			if i > 0 {
				joined += "/"
			}
			joined += validUTF8(s)
		}
		if bad {
			continue
		}
		out = append(out, File{joined, toInt(em["length"])})
	}
	return out
}

func validUTF8(s string) string {
	b := []rune{}
	for _, r := range s {
		b = append(b, r)
	}
	return string(b)
}
