//go:build !windows

package main

// Версия для Linux/macOS — нужна в основном для проверки. Звука нет, ffmpeg берётся из PATH.

import (
	"io"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"unsafe"
)

func platformInit() error { return nil }

func enterRaw() func() {
	c := exec.Command("stty", "raw", "-echo")
	c.Stdin = os.Stdin
	if c.Run() != nil {
		return func() {}
	}
	return func() {
		c := exec.Command("stty", "sane")
		c.Stdin = os.Stdin
		c.Run()
	}
}

func termSize() (int, int) {
	if c, err := strconv.Atoi(os.Getenv("AP_COLS")); err == nil {
		r, _ := strconv.Atoi(os.Getenv("AP_ROWS"))
		return c, r
	}
	var ws struct{ row, col, x, y uint16 }
	_, _, e := syscall.Syscall(syscall.SYS_IOCTL, os.Stdout.Fd(), uintptr(syscall.TIOCGWINSZ), uintptr(unsafe.Pointer(&ws)))
	if e != 0 || ws.col == 0 {
		return 120, 30
	}
	return int(ws.col), int(ws.row)
}

func setTitle(s string)           { os.Stdout.WriteString("\x1b]0;" + s + "\x07") }
func prepareCmd(cmd *exec.Cmd)    {}
func dialogSupported() bool       { return false }
func pickFile() (string, bool)    { return "", false }
func ffmpegPath() (string, error) { return exec.LookPath("ffmpeg") }
func newAudio() audioOut          { return nullAudio{} }

type nullAudio struct{}

func (nullAudio) Start(io.Reader) error { return nil }
func (nullAudio) Pause()                {}
func (nullAudio) Resume()               {}
func (nullAudio) Stop()                 {}
func (nullAudio) SetMute(bool)          {}
func (nullAudio) Available() bool       { return false }

func startGamepad(chan<- []byte) {}
func gamepadConnected() bool     { return false }
func zoomFont(int)               {}
