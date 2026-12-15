package qr

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

// Hashes of known-good SVGs (the original encoder's) for the same texts.
var want = map[string]string{
	"a1":                      "1200c1196fdb02a9c92d6210c86c8561c457952ecf680ed98e7fe95309fa821b",
	"https://relay.exampl32":  "cfbea7352b1a9883713deae9e37dbb95878b8fff27151d7be6019ebf834bd435",
	"xxxxxxxxxxxxxxxxxxxx100": "c86797c2c27fc096b54594a4d44c2c312fd06011eff8fdfb9bb7319ceb4fcffd",
	"\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9\u00e9150": "0ed9f1999a08b21367225a137534f91d7d17413d8ce2c9864b58957292f8f2c2",
	"zzzzzzzzzzzzzzzzzzzz400":  "1c56e8d98447785c53add981b6e3ecc1429c5a8500c593ee3f926490e74ade5c",
	"qqqqqqqqqqqqqqqqqqqq1200": "c289495d7cf4c5d028225dc005cc38b4cfa9ae9adb3d881dbadcafc3c9ba35b7",
}

func TestKnownSVGs(t *testing.T) {
	cases := []string{"a", "https://relay.example/j#k=abc123", strings.Repeat("x", 100), strings.Repeat("é", 150), strings.Repeat("z", 400), strings.Repeat("q", 1200)}
	for _, c := range cases {
		key := c
		if utf8.RuneCountInString(c) > 20 {
			key = string([]rune(c)[:20])
		}
		key += fmt.Sprint(utf8.RuneCountInString(c))
		s, err := SVG(c, 4)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(s))
		if got := hex.EncodeToString(sum[:]); got != want[key] {
			t.Errorf("%s: differs from the known-good SVG", key)
		}
	}
	if _, err := SVG(strings.Repeat("x", 3000), 4); err != ErrTooLong {
		t.Error("too long accepted")
	}
}
