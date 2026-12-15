// Package qr draws QR codes: byte mode, error correction M, the smallest
// version that fits. After Project Nayuki's reference encoder (MIT), cut
// down to what the pairing QR needs.
package qr

import (
	"errors"
	"fmt"
	"strings"
)

var eccPerBlock = []int{-1, 10, 16, 26, 18, 24, 16, 18, 22, 22, 26, 30, 22, 22, 24, 24, 28, 28, 26, 26,
	26, 26, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28, 28}
var blocksN = []int{-1, 1, 1, 1, 2, 2, 4, 4, 4, 5, 5, 5, 8, 9, 9, 10, 10, 11, 13, 14, 16, 17, 17, 18, 20,
	21, 23, 25, 26, 28, 29, 31, 33, 35, 37, 38, 40, 43, 45, 47, 49}

const formatM = 0

var masks = []func(x, y int) int{
	func(x, y int) int { return (x + y) % 2 },
	func(x, y int) int { return y % 2 },
	func(x, y int) int { return x % 3 },
	func(x, y int) int { return (x + y) % 3 },
	func(x, y int) int { return (x/3 + y/2) % 2 },
	func(x, y int) int { return x*y%2 + x*y%3 },
	func(x, y int) int { return (x*y%2 + x*y%3) % 2 },
	func(x, y int) int { return ((x+y)%2 + x*y%3) % 2 },
}

// ErrTooLong: the text does not fit in version 40.
var ErrTooLong = errors.New("too long for a QR code")

func rawModules(ver int) int {
	r := (16*ver+128)*ver + 64
	if ver >= 2 {
		align := ver/7 + 2
		r -= (25*align-10)*align - 55
		if ver >= 7 {
			r -= 36
		}
	}
	return r
}

func dataCodewords(ver int) int { return rawModules(ver)/8 - eccPerBlock[ver]*blocksN[ver] }

func gfMul(x, y int) int {
	z := 0
	for i := 7; i >= 0; i-- {
		z = (z << 1) ^ ((z >> 7) * 0x11D)
		z ^= ((y >> i) & 1) * x
	}
	return z
}

func rsDivisor(degree int) []int {
	r := make([]int, degree)
	r[degree-1] = 1
	root := 1
	for k := 0; k < degree; k++ {
		for j := 0; j < degree; j++ {
			r[j] = gfMul(r[j], root)
			if j+1 < degree {
				r[j] ^= r[j+1]
			}
		}
		root = gfMul(root, 0x02)
	}
	return r
}

func rsRemainder(data, divisor []int) []int {
	r := make([]int, len(divisor))
	for _, b := range data {
		factor := b ^ r[0]
		r = append(r[1:], 0)
		for i, c := range divisor {
			r[i] ^= gfMul(c, factor)
		}
	}
	return r
}

func codewords(data []byte) (int, []int, error) {
	ver, countBits, capacity := 0, 0, 0
	for v := 1; v <= 40; v++ {
		countBits = 8
		if v >= 10 {
			countBits = 16
		}
		capacity = dataCodewords(v) * 8
		if 4+countBits+len(data)*8 <= capacity {
			ver = v
			break
		}
	}
	if ver == 0 {
		return 0, nil, ErrTooLong
	}
	var bits []int
	put := func(value, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, (value>>i)&1)
		}
	}
	put(0b0100, 4)
	put(len(data), countBits)
	for _, b := range data {
		put(int(b), 8)
	}
	put(0, min(4, capacity-len(bits)))
	put(0, (8-len(bits)%8)%8)
	pad := 0xEC
	for len(bits) < capacity {
		put(pad, 8)
		pad ^= 0xEC ^ 0x11
	}
	words := make([]int, 0, len(bits)/8)
	for i := 0; i < len(bits); i += 8 {
		w := 0
		for _, b := range bits[i:min(i+8, len(bits))] {
			w = w<<1 | b
		}
		words = append(words, w)
	}
	nb, eccLen := blocksN[ver], eccPerBlock[ver]
	raw := rawModules(ver) / 8
	shortN := nb - raw%nb
	shortLen := raw / nb
	divisor := rsDivisor(eccLen)
	var blocks [][]int
	k := 0
	for i := 0; i < nb; i++ {
		n := shortLen - eccLen
		if i >= shortN {
			n++
		}
		end := min(k+n, len(words))
		chunk := append([]int{}, words[k:end]...)
		k += len(chunk)
		ecc := rsRemainder(chunk, divisor)
		if i < shortN {
			chunk = append(chunk, 0)
		}
		blocks = append(blocks, append(chunk, ecc...))
	}
	var out []int
	for i := range blocks[0] {
		for j, block := range blocks {
			if i != shortLen-eccLen || j >= shortN {
				out = append(out, block[i])
			}
		}
	}
	return ver, out, nil
}

func alignment(ver, size int) []int {
	if ver == 1 {
		return nil
	}
	align := ver/7 + 2
	step := (ver*8 + align*3 + 5) / (align*4 - 4) * 2
	var fwd []int
	for i := 0; i < align-1; i++ {
		fwd = append(fwd, size-7-i*step)
	}
	fwd = append(fwd, 6)
	out := make([]int, len(fwd))
	for i, v := range fwd {
		out[len(fwd)-1-i] = v
	}
	return out
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// Matrix is the modules row by row (true is dark), without the quiet zone.
func Matrix(text string) ([][]bool, error) {
	ver, data, err := codewords([]byte(text))
	if err != nil {
		return nil, err
	}
	size := ver*4 + 17
	dark := make([][]bool, size)
	fixed := make([][]bool, size)
	for i := range dark {
		dark[i] = make([]bool, size)
		fixed[i] = make([]bool, size)
	}
	setf := func(x, y int, on bool) { dark[y][x] = on; fixed[y][x] = true }
	for i := 0; i < size; i++ {
		setf(6, i, i%2 == 0)
		setf(i, 6, i%2 == 0)
	}
	for _, c := range [][2]int{{3, 3}, {size - 4, 3}, {3, size - 4}} {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				x, y := c[0]+dx, c[1]+dy
				if x >= 0 && x < size && y >= 0 && y < size {
					d := max(abs(dx), abs(dy))
					setf(x, y, d != 2 && d != 4)
				}
			}
		}
	}
	pos := alignment(ver, size)
	n := len(pos)
	for i := 0; i < n; i++ {
		for j := 0; j < n; j++ {
			if (i == 0 && j == 0) || (i == 0 && j == n-1) || (i == n-1 && j == 0) {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					setf(pos[i]+dx, pos[j]+dy, max(abs(dx), abs(dy)) != 1)
				}
			}
		}
	}
	formatBits := func(mask int) {
		value := formatM<<3 | mask
		rem := value
		for k := 0; k < 10; k++ {
			rem = (rem << 1) ^ ((rem >> 9) * 0x537)
		}
		bits := (value<<10 | rem) ^ 0x5412
		bit := func(i int) bool { return (bits>>i)&1 != 0 }
		for i := 0; i < 6; i++ {
			setf(8, i, bit(i))
		}
		setf(8, 7, bit(6))
		setf(8, 8, bit(7))
		setf(7, 8, bit(8))
		for i := 9; i < 15; i++ {
			setf(14-i, 8, bit(i))
		}
		for i := 0; i < 8; i++ {
			setf(size-1-i, 8, bit(i))
		}
		for i := 8; i < 15; i++ {
			setf(8, size-15+i, bit(i))
		}
		setf(8, size-8, true)
	}
	formatBits(0)
	if ver >= 7 {
		rem := ver
		for k := 0; k < 12; k++ {
			rem = (rem << 1) ^ ((rem >> 11) * 0x1F25)
		}
		bits := ver<<12 | rem
		for i := 0; i < 18; i++ {
			on := (bits>>i)&1 != 0
			a, b := size-11+i%3, i/3
			setf(a, b, on)
			setf(b, a, on)
		}
	}
	i, total := 0, len(data)*8
	for right := size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < size; vert++ {
			for j := 0; j < 2; j++ {
				x := right - j
				upward := ((right + 1) & 2) == 0
				y := vert
				if upward {
					y = size - 1 - vert
				}
				if !fixed[y][x] && i < total {
					dark[y][x] = (data[i>>3]>>(7-(i&7)))&1 != 0
					i++
				}
			}
		}
	}
	masked := func(mask int) [][]bool {
		test := masks[mask]
		out := make([][]bool, size)
		for y := 0; y < size; y++ {
			out[y] = make([]bool, size)
			for x := 0; x < size; x++ {
				out[y][x] = dark[y][x] != (!fixed[y][x] && test(x, y) == 0)
			}
		}
		return out
	}
	best, bestScore := 0, -1
	for mask := 0; mask < 8; mask++ {
		formatBits(mask)
		score := penalty(masked(mask))
		if bestScore < 0 || score < bestScore {
			best, bestScore = mask, score
		}
	}
	formatBits(best)
	return masked(best), nil
}

func penalty(m [][]bool) int {
	size, score := len(m), 0
	lineScore := func(get func(k int) bool) {
		run, started, last := 0, false, false
		for k := 0; k < size; k++ {
			v := get(k)
			if started && v == last {
				run++
				if run == 5 {
					score += 3
				} else if run > 5 {
					score++
				}
			} else {
				run, last, started = 1, v, true
			}
		}
	}
	for y := 0; y < size; y++ {
		lineScore(func(k int) bool { return m[y][k] })
	}
	for x := 0; x < size; x++ {
		lineScore(func(k int) bool { return m[k][x] })
	}
	for y := 0; y < size-1; y++ {
		for x := 0; x < size-1; x++ {
			v := m[y][x]
			if v == m[y][x+1] && v == m[y+1][x] && v == m[y+1][x+1] {
				score += 3
			}
		}
	}
	darks := 0
	for _, row := range m {
		for _, v := range row {
			if v {
				darks++
			}
		}
	}
	score += abs(darks*20-size*size*10) / (size * size) * 10
	return score
}

// SVG is the code dark on white, one unit per module.
func SVG(text string, border int) (string, error) {
	m, err := Matrix(text)
	if err != nil {
		return "", err
	}
	side := len(m) + border*2
	var path strings.Builder
	for y, row := range m {
		for x, on := range row {
			if on {
				fmt.Fprintf(&path, "M%d,%dh1v1h-1z", x+border, y+border)
			}
		}
	}
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" shape-rendering="crispEdges"><rect width="%d" height="%d" fill="#fff"/><path d="%s" fill="#000"/></svg>`,
		side, side, side, side, path.String()), nil
}
