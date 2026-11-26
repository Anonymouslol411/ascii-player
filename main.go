package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	decodeMaxW = 400 // ширина, до которой ffmpeg уменьшает кадр
	maxFPS     = 30.0
	seekStep   = 5.0
)

// Градиент символов от тёмного к светлому.
const ramp = " .'`^\",:;Il!i><~+_-?][}{1)(|\\/tfjrxnuvczXYUJCLQ0OZmwqpdbkhao*#MW&8%B@$"

const (
	modeColor = iota
	modeMono
	modeBlocks
	modeCount
)

var modeNames = []string{"цветной ASCII", "ч/б ASCII", "цветные блоки (HD)"}

// ---------- информация о видео ----------

type videoInfo struct {
	w, h     int     // размер кадра после поворота
	aspect   float64 // отображаемое соотношение сторон
	dur      float64
	fps      float64
	hasAudio bool
}

var (
	reDur    = regexp.MustCompile(`Duration: (\d+):(\d+):(\d+(?:\.\d+)?)`)
	reVideo  = regexp.MustCompile(`Stream #[^\n]*Video:[^\n]*?, (\d{2,5})x(\d{2,5})`)
	reDAR    = regexp.MustCompile(`DAR (\d+):(\d+)`)
	reFPS    = regexp.MustCompile(`, ([\d.]+) fps`)
	reRotate = regexp.MustCompile(`rotation of (-?[\d.]+)`)
)

func probe(ff, path string) (videoInfo, error) {
	var inf videoInfo
	cmd := exec.Command(ff, "-hide_banner", "-nostdin", "-i", path)
	prepareCmd(cmd)
	out, _ := cmd.CombinedOutput() // ffmpeg без выхода всегда возвращает ошибку — это нормально
	s := string(out)

	vm := reVideo.FindStringSubmatchIndex(s)
	if vm == nil {
		lines := strings.Split(strings.TrimSpace(s), "\n")
		last := ""
		if len(lines) > 0 {
			last = strings.TrimSpace(lines[len(lines)-1])
		}
		return inf, fmt.Errorf("не удалось найти видеодорожку в файле.\n%s", last)
	}
	inf.w, _ = strconv.Atoi(s[vm[2]:vm[3]])
	inf.h, _ = strconv.Atoi(s[vm[4]:vm[5]])
	videoLine := s[vm[0]:]
	if i := strings.IndexByte(videoLine, '\n'); i >= 0 {
		videoLine = videoLine[:i]
	}
	inf.aspect = float64(inf.w) / float64(inf.h)
	if m := reDAR.FindStringSubmatch(videoLine); m != nil {
		a, _ := strconv.ParseFloat(m[1], 64)
		b, _ := strconv.ParseFloat(m[2], 64)
		if a > 0 && b > 0 {
			inf.aspect = a / b
		}
	}
	if m := reRotate.FindStringSubmatch(s); m != nil {
		r, _ := strconv.ParseFloat(m[1], 64)
		if int(math.Abs(math.Round(r)))%180 == 90 {
			inf.w, inf.h = inf.h, inf.w
			inf.aspect = 1 / inf.aspect
		}
	}
	inf.fps = maxFPS
	if m := reFPS.FindStringSubmatch(videoLine); m != nil {
		if f, err := strconv.ParseFloat(m[1], 64); err == nil && f > 1 {
			inf.fps = math.Min(f, maxFPS)
		}
	}
	if m := reDur.FindStringSubmatch(s); m != nil {
		h, _ := strconv.ParseFloat(m[1], 64)
		mi, _ := strconv.ParseFloat(m[2], 64)
		se, _ := strconv.ParseFloat(m[3], 64)
		inf.dur = h*3600 + mi*60 + se
	}
	inf.hasAudio = regexp.MustCompile(`Stream #[^\n]*Audio:`).MatchString(s)
	return inf, nil
}

// ---------- звук ----------

type audioOut interface {
	Start(r io.Reader) error
	Pause()
	Resume()
	Stop()
	SetMute(bool)
	Available() bool
}

// ---------- плеер ----------

type frame struct {
	idx  int
	data []byte
}

type player struct {
	ff, path string
	inf      videoInfo
	vw, vh   int

	gen      int
	frames   chan frame
	done     chan struct{}
	vcmd     *exec.Cmd
	acmd     *exec.Cmd
	startPos float64

	clockBase  float64
	clockStart time.Time
	paused     bool
	pausedAt   float64

	muted bool
	mode  int
	audio audioOut
	rend  renderer
	last  []byte
}

func (p *player) now() float64 {
	if p.paused {
		return p.pausedAt
	}
	return p.clockBase + time.Since(p.clockStart).Seconds()
}

func (p *player) stop() {
	if p.done != nil {
		close(p.done)
		p.done = nil
	}
	if p.vcmd != nil && p.vcmd.Process != nil {
		p.vcmd.Process.Kill()
		p.vcmd.Wait()
	}
	p.vcmd = nil
	if p.acmd != nil && p.acmd.Process != nil {
		p.acmd.Process.Kill()
	}
	p.audio.Stop()
	if p.acmd != nil {
		p.acmd.Wait()
	}
	p.acmd = nil
}

func (p *player) startAt(pos float64) error {
	p.stop()
	p.gen++
	p.startPos = pos
	ss := strconv.FormatFloat(pos, 'f', 3, 64)

	vf := fmt.Sprintf("fps=%s,scale=%d:%d:flags=area", strconv.FormatFloat(p.inf.fps, 'f', 3, 64), p.vw, p.vh)
	p.vcmd = exec.Command(p.ff, "-hide_banner", "-loglevel", "error", "-nostdin",
		"-ss", ss, "-i", p.path, "-an", "-sn", "-dn", "-vf", vf,
		"-f", "rawvideo", "-pix_fmt", "rgb24", "pipe:1")
	prepareCmd(p.vcmd)
	vout, err := p.vcmd.StdoutPipe()
	if err != nil {
		return err
	}
	p.vcmd.Stderr = io.Discard
	if err := p.vcmd.Start(); err != nil {
		return err
	}
	frames := make(chan frame, 3)
	done := make(chan struct{})
	p.frames, p.done = frames, done
	size := p.vw * p.vh * 3
	go func() {
		defer close(frames)
		br := bufio.NewReaderSize(vout, size)
		for i := 0; ; i++ {
			buf := make([]byte, size)
			if _, err := io.ReadFull(br, buf); err != nil {
				return
			}
			select {
			case frames <- frame{i, buf}:
			case <-done:
				return
			}
		}
	}()

	if p.inf.hasAudio && p.audio.Available() {
		p.acmd = exec.Command(p.ff, "-hide_banner", "-loglevel", "error", "-nostdin",
			"-ss", ss, "-i", p.path, "-vn", "-sn", "-dn", "-ac", "2", "-ar", "44100",
			"-f", "s16le", "pipe:1")
		prepareCmd(p.acmd)
		aout, err := p.acmd.StdoutPipe()
		p.acmd.Stderr = io.Discard
		if err == nil && p.acmd.Start() == nil {
			p.audio.SetMute(p.muted)
			if p.paused {
				p.audio.Pause()
			} else {
				p.audio.Resume()
			}
			p.audio.Start(aout)
		} else {
			p.acmd = nil
		}
	}

	p.clockBase = pos
	p.clockStart = time.Now()
	if p.paused {
		p.pausedAt = pos
	}
	return nil
}

func (p *player) togglePause() {
	if p.paused {
		p.paused = false
		p.clockBase = p.pausedAt
		p.clockStart = time.Now()
		p.audio.Resume()
	} else {
		p.pausedAt = p.now()
		p.paused = true
		p.audio.Pause()
	}
}

func (p *player) seek(delta float64) {
	pos := p.now() + delta
	if p.inf.dur > 0 && pos > p.inf.dur-0.5 {
		pos = math.Max(0, p.inf.dur-0.5)
	}
	if pos < 0 {
		pos = 0
	}
	p.startAt(pos)
}

func fmtTime(t float64) string {
	if t < 0 {
		t = 0
	}
	s := int(t)
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%02d:%02d", s/60, s%60)
}

func (p *player) status(width int) string {
	t := p.now()
	icon := "▶"
	if p.paused {
		icon = "Ⅱ"
	}
	sound := "звук вкл"
	if !p.inf.hasAudio || !p.audio.Available() {
		sound = "без звука"
	} else if p.muted {
		sound = "звук выкл"
	}
	if gamepadConnected() {
		sound += " | геймпад"
	}
	left := fmt.Sprintf(" %s %s / %s ", icon, fmtTime(t), fmtTime(p.inf.dur))
	right := fmt.Sprintf(" %s | %s | Пробел-пауза ←→-перемотка C-режим M-звук +/- шрифт Q-выход ", modeNames[p.mode], sound)
	barW := width - utf8.RuneCountInString(left) - utf8.RuneCountInString(right) - 2
	bar := ""
	if barW >= 10 {
		if barW > 60 {
			barW = 60
		}
		filled := 0
		if p.inf.dur > 0 {
			filled = int(math.Min(1, t/p.inf.dur) * float64(barW))
		}
		bar = "[" + strings.Repeat("#", filled) + strings.Repeat("-", barW-filled) + "]"
	}
	return left + bar + right
}

func (p *player) draw(data []byte) {
	cols, rows := termSize()
	out := p.rend.render(data, p.vw, p.vh, p.inf.aspect, cols, rows, p.mode, p.status(cols-1))
	os.Stdout.Write(out)
}

type key int

const (
	keyNone key = iota
	keyQuit
	keySpace
	keyLeft
	keyRight
	keyUp
	keyDown
	keyMode
	keyMute
	keyReplay
	keyOpen
	keySmaller
	keyBigger
	keyOther
)

func parseKeys(b []byte) []key {
	var ks []key
	for i := 0; i < len(b); i++ {
		c := b[i]
		if c == 0x1b {
			if i+1 < len(b) && (b[i+1] == '[' || b[i+1] == 'O') {
				j := i + 2
				for j < len(b) && (b[j] < 0x40 || b[j] > 0x7e) {
					j++
				}
				if j < len(b) {
					switch b[j] {
					case 'C':
						ks = append(ks, keyRight)
					case 'D':
						ks = append(ks, keyLeft)
					case 'A':
						ks = append(ks, keyUp)
					case 'B':
						ks = append(ks, keyDown)
					default:
						ks = append(ks, keyOther)
					}
				}
				i = j
				continue
			}
			ks = append(ks, keyQuit)
			continue
		}
		switch c {
		case 3, 'q', 'Q':
			ks = append(ks, keyQuit)
		case ' ', 'p', 'P':
			ks = append(ks, keySpace)
		case 'c', 'C':
			ks = append(ks, keyMode)
		case 'm', 'M':
			ks = append(ks, keyMute)
		case 'r', 'R':
			ks = append(ks, keyReplay)
		case 'o', 'O':
			ks = append(ks, keyOpen)
		case '-', '_':
			ks = append(ks, keySmaller)
		case '+', '=':
			ks = append(ks, keyBigger)
		case 'a', 'A', 'h', 'H':
			ks = append(ks, keyLeft)
		case 'd', 'D', 'l', 'L':
			ks = append(ks, keyRight)
		default:
			// русская раскладка: й=q, с=c, ь=m, к=r, щ=o, з=p
			if r, _ := utf8.DecodeRune(b[i:]); r != utf8.RuneError && r > 127 {
				switch r {
				case 'й', 'Й':
					ks = append(ks, keyQuit)
				case 'с', 'С':
					ks = append(ks, keyMode)
				case 'ь', 'Ь':
					ks = append(ks, keyMute)
				case 'к', 'К':
					ks = append(ks, keyReplay)
				case 'щ', 'Щ':
					ks = append(ks, keyOpen)
				case 'з', 'З':
					ks = append(ks, keySpace)
				default:
					ks = append(ks, keyOther)
				}
				i += utf8.RuneLen(r) - 1
				continue
			}
			ks = append(ks, keyOther)
		}
	}
	return ks
}

// result of playing one file
type outcome int

const (
	outQuit outcome = iota
	outOpen
)

func (p *player) handleKey(k key) (quit bool) {
	switch k {
	case keyQuit:
		return true
	case keySpace:
		p.togglePause()
		if p.paused && p.last != nil {
			p.draw(p.last)
		}
	case keyLeft:
		p.seek(-seekStep)
	case keyRight:
		p.seek(seekStep)
	case keyUp:
		p.seek(30)
	case keyDown:
		p.seek(-30)
	case keyMode:
		p.mode = (p.mode + 1) % modeCount
		p.rend.invalidate()
		if p.last != nil {
			p.draw(p.last)
		}
	case keySmaller, keyBigger:
		if k == keySmaller {
			zoomFont(-1)
		} else {
			zoomFont(1)
		}
		p.rend.invalidate()
		if p.paused && p.last != nil {
			time.Sleep(80 * time.Millisecond) // дать окну перестроиться
			p.draw(p.last)
		}
	case keyMute:
		p.muted = !p.muted
		p.audio.SetMute(p.muted)
		if p.paused && p.last != nil {
			p.draw(p.last)
		}
	}
	return false
}

func (p *player) run(keys <-chan []byte) outcome {
	defer p.stop()
	if err := p.startAt(0); err != nil {
		showMessage("Не удалось запустить ffmpeg: " + err.Error())
		return waitEnd(keys, false)
	}
	frameDur := 1 / p.inf.fps
	dropped := 0
	pauseTick := time.NewTicker(500 * time.Millisecond)
	defer pauseTick.Stop()

	for {
		select {
		case kb := <-keys:
			for _, k := range parseKeys(kb) {
				if p.handleKey(k) {
					return outQuit
				}
			}
			continue
		case <-pauseTick.C:
			if p.paused && p.last != nil {
				p.draw(p.last) // обновить статус/размер окна во время паузы
			}
			continue
		case f, ok := <-p.frames:
			if !ok {
				p.stop()
				showMessage("Видео закончилось.   R / A — смотреть заново   O / Back — открыть другое   Q / B — выход")
				switch waitEnd(keys, true) {
				case outOpen:
					return outOpen
				case outcome(-1):
					p.paused = false
					p.startAt(0)
					continue
				default:
					return outQuit
				}
			}
			gen := p.gen
			ft := p.startPos + float64(f.idx)*frameDur

			// ждём момента показа кадра (или снятия паузы)
			for gen == p.gen && (p.paused || ft > p.now()) {
				wait := 50 * time.Millisecond
				if !p.paused {
					if d := time.Duration((ft - p.now()) * float64(time.Second)); d < wait {
						wait = d
					}
				}
				select {
				case kb := <-keys:
					for _, k := range parseKeys(kb) {
						if p.handleKey(k) {
							return outQuit
						}
					}
				case <-time.After(wait):
					if p.paused && p.last != nil {
						// перерисовка статуса не чаще раза в полсекунды
						select {
						case <-pauseTick.C:
							p.draw(p.last)
						default:
						}
					}
				}
			}
			if gen != p.gen {
				continue // была перемотка — кадр устарел
			}
			// отстаём — пропускаем кадр, но не слишком много подряд
			if p.now()-ft > frameDur && dropped < int(p.inf.fps/2) {
				dropped++
				continue
			}
			dropped = 0
			p.last = f.data
			p.draw(f.data)
		}
	}
}

// waitEnd ждёт клавишу на экране «конец». -1 = повтор.
func waitEnd(keys <-chan []byte, allowReplay bool) outcome {
	for kb := range keys {
		for _, k := range parseKeys(kb) {
			switch k {
			case keyReplay, keySpace:
				if allowReplay {
					return outcome(-1)
				}
			case keyOpen:
				return outOpen
			case keyQuit:
				return outQuit
			}
		}
	}
	return outQuit
}

func showMessage(msg string) {
	cols, rows := termSize()
	pad := (cols - utf8.RuneCountInString(msg)) / 2
	if pad < 0 {
		pad = 0
	}
	fmt.Fprintf(os.Stdout, "\x1b[0m\x1b[2J\x1b[%d;%dH\x1b[1m%s\x1b[0m", rows/2, pad+1, msg)
}

// ---------- вход ----------

func askPathConsole() string {
	fmt.Println()
	fmt.Println("  Перетащи видеофайл (mp4) в это окно и нажми Enter,")
	fmt.Println("  или вставь путь к нему. Пустая строка — выход.")
	fmt.Print("\n  > ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "& ") // PowerShell при перетаскивании
	line = strings.Trim(line, "\"' ")
	return line
}

func choosePath() string {
	if p, ok := pickFile(); ok {
		return p
	}
	if !dialogSupported() {
		return askPathConsole()
	}
	return ""
}

func fatal(msg string) {
	os.Stdout.WriteString("\x1b[0m\x1b[?25h\x1b[?1049l")
	fmt.Fprintln(os.Stderr, "\n  Ошибка: "+msg)
	fmt.Fprint(os.Stderr, "\n  Нажми Enter, чтобы закрыть...")
	bufio.NewReader(os.Stdin).ReadString('\n')
	os.Exit(1)
}

func main() {
	if err := platformInit(); err != nil {
		fatal(err.Error())
	}
	setTitle("ASCII Video Player")

	fmt.Println("  ASCII Video Player")
	ff, err := ffmpegPath()
	if err != nil {
		fatal("ffmpeg: " + err.Error())
	}

	path := ""
	if len(os.Args) > 1 {
		path = strings.Join(os.Args[1:], " ")
	} else {
		path = choosePath()
	}
	if path == "" {
		return
	}

	audio := newAudio()
	mode := modeColor
	muted := false

	var keys chan []byte
	var restore func()

	for path != "" {
		if _, err := os.Stat(path); err != nil {
			if restore != nil {
				restore()
			}
			fatal("файл не найден: " + path)
		}
		inf, err := probe(ff, path)
		if err != nil {
			if restore != nil {
				restore()
			}
			fatal(err.Error())
		}
		if restore == nil {
			restore = enterRaw()
			os.Stdout.WriteString("\x1b[?1049h\x1b[?25l\x1b[2J")
			keys = make(chan []byte, 16)
			go func() {
				buf := make([]byte, 64)
				for {
					n, err := os.Stdin.Read(buf)
					if n > 0 {
						b := make([]byte, n)
						copy(b, buf[:n])
						keys <- b
					}
					if err != nil {
						if errors.Is(err, io.EOF) {
							time.Sleep(50 * time.Millisecond)
							continue
						}
						return
					}
				}
			}()
			startGamepad(keys)
		}
		setTitle("ASCII Player — " + filepath.Base(path))

		vw := inf.w
		if vw > decodeMaxW {
			vw = decodeMaxW
		}
		vw &^= 1
		vh := int(float64(vw)/inf.aspect+0.5) &^ 1
		if vw < 2 {
			vw = 2
		}
		if vh < 2 {
			vh = 2
		}
		p := &player{ff: ff, path: path, inf: inf, vw: vw, vh: vh, audio: audio, mode: mode, muted: muted}
		res := p.run(keys)
		mode, muted = p.mode, p.muted
		path = ""
		if res == outOpen {
			if np, ok := pickFile(); ok {
				path = np
			}
		}
	}
	if restore != nil {
		restore()
		os.Stdout.WriteString("\x1b[0m\x1b[?25h\x1b[?1049l")
	}
}
