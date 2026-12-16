package config

import (
	"math"
	"strconv"
	"strings"

	"github.com/MrNosferatu/Aria-Download-Manager/internal/pyx"
)

// How qBittorrent fetches a new torrent's pieces (torrent.piece_order).
const (
	PieceTogether  = "together"   // every file at once, rarest pieces first
	PieceInOrder   = "in-order"   // sequential: one file after another
	PieceFirstLast = "first-last" // each file's first and last pieces early
)

// PieceOrders are the piece_order values.
var PieceOrders = []string{PieceTogether, PieceInOrder, PieceFirstLast}

// The settings UIs' keys for torrent.piece_order and torrent.stalled_to_back.
const (
	PieceOrderKey   = "torrent-piece-order"
	StalledKey      = "torrent-stalled-minutes"
	StalledBelowKey = "torrent-stalled-below"
)

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// ParseSpeed: aria2-style speed ("500K", "2M") to bytes per second.
func ParseSpeed(v any) int64 {
	text := "0"
	if pyx.Truthy(v) {
		text = pyx.Str(v)
	}
	text = strings.ToUpper(strings.TrimSpace(text))
	text = strings.TrimRight(text, "B")
	text = strings.TrimRight(text, "/S")
	if text == "" {
		return 0
	}
	scale := 1.0
	switch text[len(text)-1] {
	case 'K':
		scale = 1024
	case 'M':
		scale = 1024 * 1024
	case 'G':
		scale = 1024 * 1024 * 1024
	}
	if scale != 1 {
		text = text[:len(text)-1]
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(text), 64)
	if err != nil || math.IsNaN(f) {
		return 0
	}
	n := int64(f * scale)
	if n < 0 {
		return 0
	}
	return n
}
