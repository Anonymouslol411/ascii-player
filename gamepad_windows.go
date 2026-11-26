//go:build windows

package main

import (
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// Действия, которые можно делать с геймпада.
const (
	actPause = 1 << iota
	actQuit
	actMode
	actMute
	actOpen
	actLeft
	actRight
	actFwd  // +30 с
	actBack // -30 с
	actSmaller
	actBigger
)

var actKeys = map[int]string{
	actPause:   " ",
	actQuit:    "q",
	actMode:    "c",
	actMute:    "m",
	actOpen:    "o",
	actLeft:    "\x1b[D",
	actRight:   "\x1b[C",
	actFwd:     "\x1b[A",
	actBack:    "\x1b[B",
	actSmaller: "-",
	actBigger:  "+",
}

const repeatMask = actLeft | actRight | actFwd | actBack | actSmaller | actBigger

var padConnected atomic.Bool

func gamepadConnected() bool { return padConnected.Load() }

// ---------- XInput (Xbox и совместимые) ----------

type xinputState struct {
	packet  uint32
	buttons uint16
	lt, rt  uint8
	lx, ly  int16
	rx, ry  int16
}

var xinputGetState *syscall.LazyProc

func loadXInput() {
	for _, name := range []string{"xinput1_4.dll", "xinput1_3.dll", "xinput9_1_0.dll"} {
		d := syscall.NewLazyDLL(name)
		if d.Load() == nil {
			p := d.NewProc("XInputGetState")
			if p.Find() == nil {
				xinputGetState = p
				return
			}
		}
	}
}

func xinputActions(s *xinputState) int {
	a := 0
	b := s.buttons
	if b&0x1000 != 0 || b&0x0010 != 0 { // A, Start
		a |= actPause
	}
	if b&0x2000 != 0 { // B
		a |= actQuit
	}
	if b&0x4000 != 0 { // X
		a |= actMode
	}
	if b&0x8000 != 0 { // Y
		a |= actMute
	}
	if b&0x0020 != 0 { // Back / View
		a |= actOpen
	}
	if b&0x0004 != 0 || s.lx < -16000 { // ← крестовины или стик
		a |= actLeft
	}
	if b&0x0008 != 0 || s.lx > 16000 {
		a |= actRight
	}
	if b&0x0001 != 0 || b&0x0200 != 0 || s.rt > 100 { // ↑, RB, RT
		a |= actFwd
	}
	if b&0x0002 != 0 || b&0x0100 != 0 || s.lt > 100 { // ↓, LB, LT
		a |= actBack
	}
	if s.ry < -16000 || b&0x0040 != 0 { // правый стик вниз или нажатие левого стика
		a |= actSmaller
	}
	if s.ry > 16000 || b&0x0080 != 0 { // правый стик вверх или нажатие правого стика
		a |= actBigger
	}
	return a
}

// ---------- winmm (обычные USB/DirectInput джойстики) ----------

type joyInfoEx struct {
	size, flags                uint32
	x, y, z, r, u, v           uint32
	buttons, buttonNumber, pov uint32
	reserved1, reserved2       uint32
}

var procJoyGetPosEx = winmm.NewProc("joyGetPosEx")

func joyActions(j *joyInfoEx) int {
	a := 0
	btn := func(n int) bool { return j.buttons&(1<<(n-1)) != 0 }
	if btn(1) || btn(10) { // 1 и Start
		a |= actPause
	}
	if btn(2) {
		a |= actQuit
	}
	if btn(3) {
		a |= actMode
	}
	if btn(4) {
		a |= actMute
	}
	if btn(9) { // Select / Back
		a |= actOpen
	}
	if btn(5) || btn(7) {
		a |= actBack
	}
	if btn(6) || btn(8) {
		a |= actFwd
	}
	if btn(11) || j.r > 53000 { // L3 или правый стик вниз
		a |= actSmaller
	}
	if btn(12) || j.r < 12000 { // R3 или правый стик вверх
		a |= actBigger
	}
	if j.x < 12000 {
		a |= actLeft
	}
	if j.x > 53000 {
		a |= actRight
	}
	if j.y < 12000 {
		a |= actFwd
	}
	if j.y > 53000 {
		a |= actBack
	}
	if p := j.pov; p != 0xFFFF && p <= 36000 {
		switch {
		case p >= 31500 || p <= 4500:
			a |= actFwd
		case p > 4500 && p < 13500:
			a |= actRight
		case p >= 13500 && p <= 22500:
			a |= actBack
		default:
			a |= actLeft
		}
	}
	return a
}

// ---------- опрос ----------

func startGamepad(keys chan<- []byte) {
	loadXInput()
	go func() {
		var xActive [4]bool
		var joyActive [16]bool
		lastScan := time.Time{}
		prev := 0
		var heldSince, lastRepeat time.Time

		for {
			rescan := time.Since(lastScan) > 2*time.Second
			if rescan {
				lastScan = time.Now()
			}
			cur := 0
			anyX := false
			if xinputGetState != nil {
				for i := 0; i < 4; i++ {
					if !xActive[i] && !rescan {
						continue // опрос отключённых слотов XInput медленный — делаем его редко
					}
					var s xinputState
					r, _, _ := xinputGetState.Call(uintptr(i), uintptr(unsafe.Pointer(&s)))
					xActive[i] = r == 0
					if xActive[i] {
						anyX = true
						cur |= xinputActions(&s)
					}
				}
			}
			anyJoy := false
			if !anyX && procJoyGetPosEx.Find() == nil { // Xbox-геймпады видны и тут — не дублируем
				for i := 0; i < 16; i++ {
					if !joyActive[i] && !rescan {
						continue
					}
					j := joyInfoEx{flags: 0xFF} // JOY_RETURNALL
					j.size = uint32(unsafe.Sizeof(j))
					r, _, _ := procJoyGetPosEx.Call(uintptr(i), uintptr(unsafe.Pointer(&j)))
					joyActive[i] = r == 0
					if joyActive[i] {
						anyJoy = true
						cur |= joyActions(&j)
					}
				}
			}
			padConnected.Store(anyX || anyJoy)

			now := time.Now()
			pressed := cur &^ prev
			for act, k := range actKeys {
				if pressed&act != 0 {
					send(keys, k)
				}
			}
			if pressed&repeatMask != 0 {
				heldSince, lastRepeat = now, now
			}
			// удержание направления — повтор перемотки
			if held := cur & prev & repeatMask; held != 0 && now.Sub(heldSince) > 500*time.Millisecond && now.Sub(lastRepeat) > 250*time.Millisecond {
				lastRepeat = now
				for act, k := range actKeys {
					if held&act != 0 {
						send(keys, k)
					}
				}
			}
			prev = cur
			time.Sleep(30 * time.Millisecond)
		}
	}()
}

func send(keys chan<- []byte, k string) {
	select {
	case keys <- []byte(k):
	default:
	}
}
