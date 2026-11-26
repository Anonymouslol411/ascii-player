//go:build windows

package main

import (
	"os"
	"syscall"
	"unsafe"
)

var (
	user32                          = syscall.NewLazyDLL("user32.dll")
	procKeybdEvent                  = user32.NewProc("keybd_event")
	procMouseEvent                  = user32.NewProc("mouse_event")
	procGetClientRect               = user32.NewProc("GetClientRect")
	procGetClassNameW               = user32.NewProc("GetClassNameW")
	procIsWindowVisible             = user32.NewProc("IsWindowVisible")
	procGetCurrentConsoleFontEx     = kernel32.NewProc("GetCurrentConsoleFontEx")
	procSetCurrentConsoleFontEx     = kernel32.NewProc("SetCurrentConsoleFontEx")
	procGetLargestConsoleWindowSize = kernel32.NewProc("GetLargestConsoleWindowSize")
	procSetConsoleScreenBufferSize  = kernel32.NewProc("SetConsoleScreenBufferSize")
	procSetConsoleWindowInfo        = kernel32.NewProc("SetConsoleWindowInfo")
)

type consoleFontInfoEx struct {
	size       uint32
	font       uint32
	fontSize   coord
	fontFamily uint32
	fontWeight uint32
	faceName   [32]uint16
}

var fontSteps = []int16{2, 3, 4, 5, 6, 7, 8, 10, 12, 14, 16, 18, 20, 24, 28, 36}

// Настоящее окно старой консоли Windows (а не скрытое окно-заглушка Windows Terminal).
func isClassicConsole() bool {
	if os.Getenv("WT_SESSION") != "" {
		return false
	}
	hwnd, _, _ := procGetConsoleWindow.Call()
	if hwnd == 0 {
		return false
	}
	if v, _, _ := procIsWindowVisible.Call(hwnd); v == 0 {
		return false
	}
	buf := make([]uint16, 64)
	procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return syscall.UTF16ToString(buf) == "ConsoleWindowClass"
}

// zoomFont: dir < 0 — шрифт мельче (больше деталей), dir > 0 — крупнее.
func zoomFont(dir int) {
	classic := isClassicConsole()
	if classic && conhostZoom(dir) {
		return
	}
	if classic {
		// запасной способ для старой консоли: Ctrl + колёсико мыши
		delta := int32(-120)
		if dir > 0 {
			delta = 120
		}
		procKeybdEvent.Call(0x11, 0, 0, 0)
		procMouseEvent.Call(0x0800, 0, 0, uintptr(uint32(delta)), 0) // MOUSEEVENTF_WHEEL
		procKeybdEvent.Call(0x11, 0, 2, 0)
		return
	}
	{
		// Windows Terminal и другие терминалы: жмём Ctrl + «-» / Ctrl + «=» за пользователя
		vk := uintptr(0xBD) // VK_OEM_MINUS
		if dir > 0 {
			vk = 0xBB // VK_OEM_PLUS
		}
		procKeybdEvent.Call(0x11, 0, 0, 0) // Ctrl
		procKeybdEvent.Call(vk, 0, 0, 0)
		procKeybdEvent.Call(vk, 0, 2, 0) // KEYEVENTF_KEYUP
		procKeybdEvent.Call(0x11, 0, 2, 0)
	}
}

func packCoord(x, y int16) uintptr { return uintptr(uint32(uint16(x)) | uint32(uint16(y))<<16) }

// Классическая консоль Windows: меняем шрифт и растягиваем окно на ту же площадь.
func conhostZoom(dir int) bool {
	var cfi consoleFontInfoEx
	cfi.size = uint32(unsafe.Sizeof(cfi))
	if r, _, _ := procGetCurrentConsoleFontEx.Call(uintptr(hStdout), 0, uintptr(unsafe.Pointer(&cfi))); r == 0 {
		return false
	}
	hwnd, _, _ := procGetConsoleWindow.Call()
	var rc struct{ l, t, r, b int32 }
	if hwnd == 0 {
		return false
	}
	procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
	pw, ph := int(rc.r-rc.l), int(rc.b-rc.t)

	cur := cfi.fontSize.y
	idx := 0
	for i, s := range fontSteps {
		if s <= cur {
			idx = i
		}
	}
	if dir > 0 && fontSteps[idx] <= cur {
		idx++
	} else if dir < 0 {
		idx--
	}
	if idx < 0 || idx >= len(fontSteps) {
		return true // уже предел
	}
	cfi.fontSize = coord{0, fontSteps[idx]}
	if r, _, _ := procSetCurrentConsoleFontEx.Call(uintptr(hStdout), 0, uintptr(unsafe.Pointer(&cfi))); r == 0 {
		return false
	}
	want := cfi.fontSize.y
	procGetCurrentConsoleFontEx.Call(uintptr(hStdout), 0, uintptr(unsafe.Pointer(&cfi)))
	if cfi.fontSize.y == cur && want != cur {
		return false // шрифт не поменялся — пусть сработает запасной способ
	}
	fx, fy := int(cfi.fontSize.x), int(cfi.fontSize.y)
	if fy <= 0 {
		return true
	}
	if fx <= 0 {
		fx = (fy + 1) / 2
	}
	if pw <= 0 || ph <= 0 {
		return true
	}
	cols, rows := pw/fx, ph/fy
	lg, _, _ := procGetLargestConsoleWindowSize.Call(uintptr(hStdout))
	if mx, my := int(int16(lg&0xFFFF)), int(int16(lg>>16)); mx > 0 && my > 0 {
		cols, rows = min(cols, mx), min(rows, my)
	}
	cols, rows = max(cols, 20), max(rows, 8)
	tiny := smallRect{0, 0, 0, 0}
	procSetConsoleWindowInfo.Call(uintptr(hStdout), 1, uintptr(unsafe.Pointer(&tiny)))
	procSetConsoleScreenBufferSize.Call(uintptr(hStdout), packCoord(int16(cols), int16(rows)))
	win := smallRect{0, 0, int16(cols - 1), int16(rows - 1)}
	procSetConsoleWindowInfo.Call(uintptr(hStdout), 1, uintptr(unsafe.Pointer(&win)))
	return true
}
