package main

import (
	"strconv"
	"unicode/utf8"
)

type renderer struct {
	cols, rows, mode int
	vw, vh           int
	gw, gh           int // размер картинки в символах
	offX, offY       int
	xs, ys           []int // границы ячеек в пикселях исходного кадра
	buf              []byte
	lut              [256]byte
}

func (r *renderer) invalidate() { r.cols = -1 }

func (r *renderer) layout(vw, vh int, aspect float64, cols, rows, mode int) bool {
	if r.cols == cols && r.rows == rows && r.mode == mode && r.vw == vw && r.vh == vh {
		return false
	}
	r.cols, r.rows, r.mode, r.vw, r.vh = cols, rows, mode, vw, vh
	cw := cols - 1 // не трогаем последнюю колонку, чтобы не было переноса строк
	ah := rows - 1 // последняя строка — статус
	if cw < 1 {
		cw = 1
	}
	if ah < 1 {
		ah = 1
	}
	// символ консоли примерно вдвое выше, чем шире
	gw := cw
	gh := int(float64(gw)/aspect/2 + 0.5)
	if gh > ah {
		gh = ah
		gw = int(float64(gh)*2*aspect + 0.5)
		if gw > cw {
			gw = cw
		}
	}
	if gw < 1 {
		gw = 1
	}
	if gh < 1 {
		gh = 1
	}
	r.gw, r.gh = gw, gh
	r.offX, r.offY = (cw-gw)/2, (ah-gh)/2

	py := gh
	if mode == modeBlocks {
		py = gh * 2
	}
	r.xs = bounds(vw, gw)
	r.ys = bounds(vh, py)

	for i := range r.lut {
		r.lut[i] = ramp[i*(len(ramp)-1)/255]
	}
	return true
}

func bounds(n, parts int) []int {
	b := make([]int, parts+1)
	for i := 0; i <= parts; i++ {
		b[i] = i * n / parts // для i < parts всегда < n; avg расширит пустой диапазон до 1 пикселя
	}
	return b
}

func avg(data []byte, vw, x0, x1, y0, y1 int) (int, int, int) {
	var sr, sg, sb, n int
	if x1 <= x0 {
		x1 = x0 + 1
	}
	if y1 <= y0 {
		y1 = y0 + 1
	}
	for y := y0; y < y1; y++ {
		row := data[(y*vw+x0)*3 : (y*vw+x1)*3]
		for i := 0; i+2 < len(row); i += 3 {
			sr += int(row[i])
			sg += int(row[i+1])
			sb += int(row[i+2])
		}
		n += x1 - x0
	}
	if n == 0 {
		return 0, 0, 0
	}
	return sr / n, sg / n, sb / n
}

func appendRGB(b []byte, r, g, bl int) []byte {
	b = strconv.AppendInt(b, int64(r), 10)
	b = append(b, ';')
	b = strconv.AppendInt(b, int64(g), 10)
	b = append(b, ';')
	return strconv.AppendInt(b, int64(bl), 10)
}

func appendPos(b []byte, row, col int) []byte {
	b = append(b, 0x1b, '[')
	b = strconv.AppendInt(b, int64(row), 10)
	b = append(b, ';')
	b = strconv.AppendInt(b, int64(col), 10)
	return append(b, 'H')
}

func (r *renderer) render(data []byte, vw, vh int, aspect float64, cols, rows, mode int, status string) []byte {
	b := r.buf[:0]
	if r.layout(vw, vh, aspect, cols, rows, mode) {
		b = append(b, "\x1b[0m\x1b[2J"...)
	}
	vhMax := len(data) / 3 / vw
	clampY := func(y int) int {
		if y > vhMax {
			return vhMax
		}
		return y
	}

	for cy := 0; cy < r.gh; cy++ {
		b = appendPos(b, r.offY+cy+1, r.offX+1)
		lr, lg, lb := -1, -1, -1
		br, bg, bb := -1, -1, -1
		switch mode {
		case modeMono:
			b = append(b, "\x1b[0m"...)
			y0, y1 := clampY(r.ys[cy]), clampY(r.ys[cy+1])
			for cx := 0; cx < r.gw; cx++ {
				cr, cg, cb := avg(data, vw, r.xs[cx], r.xs[cx+1], y0, y1)
				l := (cr*299 + cg*587 + cb*114) / 1000
				b = append(b, r.lut[l])
			}
		case modeColor:
			y0, y1 := clampY(r.ys[cy]), clampY(r.ys[cy+1])
			for cx := 0; cx < r.gw; cx++ {
				cr, cg, cb := avg(data, vw, r.xs[cx], r.xs[cx+1], y0, y1)
				l := (cr*299 + cg*587 + cb*114) / 1000
				ch := r.lut[l]
				if ch != ' ' {
					qr, qg, qb := cr&^3, cg&^3, cb&^3
					if qr != lr || qg != lg || qb != lb {
						b = append(b, "\x1b[38;2;"...)
						b = appendRGB(b, qr, qg, qb)
						b = append(b, 'm')
						lr, lg, lb = qr, qg, qb
					}
				}
				b = append(b, ch)
			}
		case modeBlocks:
			t0, t1 := clampY(r.ys[cy*2]), clampY(r.ys[cy*2+1])
			u0, u1 := clampY(r.ys[cy*2+1]), clampY(r.ys[cy*2+2])
			for cx := 0; cx < r.gw; cx++ {
				x0, x1 := r.xs[cx], r.xs[cx+1]
				tr, tg, tb := avg(data, vw, x0, x1, t0, t1)
				ur, ug, ub := avg(data, vw, x0, x1, u0, u1)
				tr, tg, tb = tr&^3, tg&^3, tb&^3
				ur, ug, ub = ur&^3, ug&^3, ub&^3
				if tr != lr || tg != lg || tb != lb {
					b = append(b, "\x1b[38;2;"...)
					b = appendRGB(b, tr, tg, tb)
					b = append(b, 'm')
					lr, lg, lb = tr, tg, tb
				}
				if ur != br || ug != bg || ub != bb {
					b = append(b, "\x1b[48;2;"...)
					b = appendRGB(b, ur, ug, ub)
					b = append(b, 'm')
					br, bg, bb = ur, ug, ub
				}
				b = append(b, "▀"...)
			}
		}
		b = append(b, "\x1b[0m"...)
	}

	// строка статуса
	w := cols - 1
	if w < 1 {
		w = 1
	}
	st := []rune(status)
	if len(st) > w {
		st = st[:w]
	}
	b = appendPos(b, rows, 1)
	b = append(b, "\x1b[0m\x1b[7m"...)
	b = append(b, string(st)...)
	for i := utf8.RuneCountInString(string(st)); i < w; i++ {
		b = append(b, ' ')
	}
	b = append(b, "\x1b[0m"...)
	r.buf = b
	return b
}
