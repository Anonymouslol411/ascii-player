//go:build windows

package main

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

//go:embed ffmpeg.exe.gz
var ffmpegGz []byte

const ffmpegVersion = "9.0.2"

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	comdlg32 = syscall.NewLazyDLL("comdlg32.dll")
	winmm    = syscall.NewLazyDLL("winmm.dll")
	ole32    = syscall.NewLazyDLL("ole32.dll")

	procCoInitializeEx = ole32.NewProc("CoInitializeEx")
	procCoUninitialize = ole32.NewProc("CoUninitialize")

	procGetConsoleMode             = kernel32.NewProc("GetConsoleMode")
	procSetConsoleMode             = kernel32.NewProc("SetConsoleMode")
	procSetConsoleOutputCP         = kernel32.NewProc("SetConsoleOutputCP")
	procSetConsoleCP               = kernel32.NewProc("SetConsoleCP")
	procSetConsoleTitleW           = kernel32.NewProc("SetConsoleTitleW")
	procGetConsoleScreenBufferInfo = kernel32.NewProc("GetConsoleScreenBufferInfo")
	procCreateJobObjectW           = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject    = kernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject   = kernel32.NewProc("AssignProcessToJobObject")
	procGetCurrentProcess          = kernel32.NewProc("GetCurrentProcess")
	procGetConsoleWindow           = kernel32.NewProc("GetConsoleWindow")

	procGetOpenFileNameW = comdlg32.NewProc("GetOpenFileNameW")

	procWaveOutOpen            = winmm.NewProc("waveOutOpen")
	procWaveOutPrepareHeader   = winmm.NewProc("waveOutPrepareHeader")
	procWaveOutUnprepareHeader = winmm.NewProc("waveOutUnprepareHeader")
	procWaveOutWrite           = winmm.NewProc("waveOutWrite")
	procWaveOutPause           = winmm.NewProc("waveOutPause")
	procWaveOutRestart         = winmm.NewProc("waveOutRestart")
	procWaveOutReset           = winmm.NewProc("waveOutReset")
	procWaveOutSetVolume       = winmm.NewProc("waveOutSetVolume")
)

var hStdin, hStdout syscall.Handle

func platformInit() error {
	var err error
	hStdin, err = syscall.GetStdHandle(syscall.STD_INPUT_HANDLE)
	if err != nil {
		return err
	}
	hStdout, err = syscall.GetStdHandle(syscall.STD_OUTPUT_HANDLE)
	if err != nil {
		return err
	}
	procSetConsoleOutputCP.Call(65001)
	procSetConsoleCP.Call(65001)

	var mode uint32
	if r, _, _ := procGetConsoleMode.Call(uintptr(hStdout), uintptr(unsafe.Pointer(&mode))); r != 0 {
		// ENABLE_PROCESSED_OUTPUT | ENABLE_VIRTUAL_TERMINAL_PROCESSING
		if r, _, _ := procSetConsoleMode.Call(uintptr(hStdout), uintptr(mode|0x1|0x4)); r == 0 {
			return errors.New("консоль не поддерживает ANSI-цвета. Нужна Windows 10 или новее (лучше Windows Terminal)")
		}
	}
	killChildrenOnExit()
	return nil
}

// Все дочерние ffmpeg умрут вместе с плеером, даже если окно закрыли крестиком.
func killChildrenOnExit() {
	job, _, _ := procCreateJobObjectW.Call(0, 0)
	if job == 0 {
		return
	}
	var info [144]byte                             // JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	*(*uint32)(unsafe.Pointer(&info[16])) = 0x2000 // JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	procSetInformationJobObject.Call(job, 9, uintptr(unsafe.Pointer(&info[0])), uintptr(len(info)))
	self, _, _ := procGetCurrentProcess.Call()
	procAssignProcessToJobObject.Call(job, self)
}

func enterRaw() func() {
	var old uint32
	procGetConsoleMode.Call(uintptr(hStdin), uintptr(unsafe.Pointer(&old)))
	// убрать: PROCESSED(1) LINE(2) ECHO(4) MOUSE(0x10) QUICK_EDIT(0x40)
	// добавить: EXTENDED_FLAGS(0x80) VIRTUAL_TERMINAL_INPUT(0x200)
	nm := (old &^ (0x1 | 0x2 | 0x4 | 0x10 | 0x40)) | 0x80 | 0x200
	procSetConsoleMode.Call(uintptr(hStdin), uintptr(nm))
	return func() {
		procSetConsoleMode.Call(uintptr(hStdin), uintptr(old|0x80))
	}
}

type coord struct{ x, y int16 }
type smallRect struct{ left, top, right, bottom int16 }
type consoleInfo struct {
	size       coord
	cursor     coord
	attrs      uint16
	window     smallRect
	maxWinSize coord
}

func termSize() (int, int) {
	var ci consoleInfo
	r, _, _ := procGetConsoleScreenBufferInfo.Call(uintptr(hStdout), uintptr(unsafe.Pointer(&ci)))
	if r == 0 {
		return 120, 30
	}
	w := int(ci.window.right-ci.window.left) + 1
	h := int(ci.window.bottom-ci.window.top) + 1
	if w < 10 {
		w = 10
	}
	if h < 5 {
		h = 5
	}
	return w, h
}

func setTitle(s string) {
	p, _ := syscall.UTF16PtrFromString(s)
	procSetConsoleTitleW.Call(uintptr(unsafe.Pointer(p)))
}

func prepareCmd(cmd *exec.Cmd) {
	// CREATE_NO_WINDOW: ffmpeg не получает консоль и не мешает нашему выводу
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
}

// ---------- диалог выбора файла ----------

type openFileName struct {
	structSize    uint32
	owner         uintptr
	instance      uintptr
	filter        *uint16
	customFilter  *uint16
	maxCustFilter uint32
	filterIndex   uint32
	file          *uint16
	maxFile       uint32
	fileTitle     *uint16
	maxFileTitle  uint32
	initialDir    *uint16
	title         *uint16
	flags         uint32
	fileOffset    uint16
	fileExtension uint16
	defExt        *uint16
	custData      uintptr
	hook          uintptr
	templateName  *uint16
	reserved      uintptr
	reserved2     uint32
	flagsEx       uint32
}

func dialogSupported() bool { return procGetOpenFileNameW.Find() == nil }

func pickFile() (string, bool) {
	if !dialogSupported() {
		return "", false
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if r, _, _ := procCoInitializeEx.Call(0, 0x2|0x4); r == 0 || r == 1 { // STA, без OLE1DDE
		defer procCoUninitialize.Call()
	}
	filter := utf16.Encode([]rune("Видео (*.mp4;*.mkv;*.avi;*.mov;*.webm;*.wmv;*.flv;*.m4v;*.gif)\x00*.mp4;*.mkv;*.avi;*.mov;*.webm;*.wmv;*.flv;*.m4v;*.gif\x00Все файлы (*.*)\x00*.*\x00\x00"))
	title, _ := syscall.UTF16PtrFromString("Выбери видео для ASCII-плеера")
	buf := make([]uint16, 32768)
	owner, _, _ := procGetConsoleWindow.Call()
	ofn := openFileName{
		owner:   owner,
		filter:  &filter[0],
		file:    &buf[0],
		maxFile: uint32(len(buf)),
		title:   title,
		// OFN_FILEMUSTEXIST | OFN_PATHMUSTEXIST | OFN_EXPLORER | OFN_NOCHANGEDIR
		flags: 0x1000 | 0x800 | 0x80000 | 0x8,
	}
	ofn.structSize = uint32(unsafe.Sizeof(ofn))
	r, _, _ := procGetOpenFileNameW.Call(uintptr(unsafe.Pointer(&ofn)))
	if r == 0 {
		return "", false
	}
	return syscall.UTF16ToString(buf), true
}

// ---------- встроенный ffmpeg ----------

func ffmpegPath() (string, error) {
	dir, err := os.UserCacheDir() // %LOCALAPPDATA%
	if err != nil {
		dir = os.TempDir()
	}
	dir = filepath.Join(dir, "ASCIIPlayer")
	exe := filepath.Join(dir, "ffmpeg-"+ffmpegVersion+".exe")
	if st, err := os.Stat(exe); err == nil && st.Size() > 1<<20 {
		return exe, nil
	}
	os.Stdout.WriteString("  Первый запуск: распаковываю ffmpeg (~100 МБ), это займёт несколько секунд...\n")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	zr, err := gzip.NewReader(bytes.NewReader(ffmpegGz))
	if err != nil {
		return "", err
	}
	tmp := exe + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(f, zr); err != nil {
		f.Close()
		os.Remove(tmp)
		return "", err
	}
	f.Close()
	if err := os.Rename(tmp, exe); err != nil {
		return "", err
	}
	return exe, nil
}

// ---------- звук через winmm ----------

const (
	audioBufs    = 8
	audioBufSize = 44100 * 4 / 20 // 50 мс
	whdrDone     = 0x1
	whdrPrepared = 0x2
)

type waveFormatEx struct {
	formatTag      uint16
	channels       uint16
	samplesPerSec  uint32
	avgBytesPerSec uint32
	blockAlign     uint16
	bitsPerSample  uint16
	cbSize         uint16
}

type waveHdr struct {
	data          *byte
	bufferLength  uint32
	bytesRecorded uint32
	user          uintptr
	flags         uint32
	loops         uint32
	next          uintptr
	reserved      uintptr
}

type winAudio struct {
	h    uintptr
	ok   bool
	hdrs [audioBufs]waveHdr
	data [audioBufs][]byte
	mu   sync.Mutex
	stop chan struct{}
	wg   sync.WaitGroup
}

func newAudio() audioOut {
	a := &winAudio{}
	wf := waveFormatEx{formatTag: 1, channels: 2, samplesPerSec: 44100, avgBytesPerSec: 44100 * 4, blockAlign: 4, bitsPerSample: 16}
	r, _, _ := procWaveOutOpen.Call(uintptr(unsafe.Pointer(&a.h)), 0xFFFFFFFF, uintptr(unsafe.Pointer(&wf)), 0, 0, 0)
	a.ok = r == 0
	for i := range a.data {
		a.data[i] = make([]byte, audioBufSize)
	}
	return a
}

func (a *winAudio) Available() bool { return a.ok }

func (a *winAudio) Start(r io.Reader) error {
	if !a.ok {
		return errors.New("нет аудиоустройства")
	}
	a.Stop()
	a.stop = make(chan struct{})
	stop := a.stop
	first := make(chan struct{})
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		signalled := false
		defer func() {
			if !signalled {
				close(first)
			}
		}()
		hs := uintptr(unsafe.Sizeof(waveHdr{}))
		for i := 0; ; i = (i + 1) % audioBufs {
			h := &a.hdrs[i]
			// ждём, пока буфер освободится
			for {
				f := atomic.LoadUint32(&h.flags)
				if f&whdrPrepared == 0 || f&whdrDone != 0 {
					break
				}
				select {
				case <-stop:
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
			select {
			case <-stop:
				return
			default:
			}
			n, _ := io.ReadFull(r, a.data[i])
			n &^= 3
			if n == 0 {
				return
			}
			a.mu.Lock()
			if atomic.LoadUint32(&h.flags)&whdrPrepared != 0 {
				procWaveOutUnprepareHeader.Call(a.h, uintptr(unsafe.Pointer(h)), hs)
			}
			*h = waveHdr{data: &a.data[i][0], bufferLength: uint32(n)}
			procWaveOutPrepareHeader.Call(a.h, uintptr(unsafe.Pointer(h)), hs)
			procWaveOutWrite.Call(a.h, uintptr(unsafe.Pointer(h)), hs)
			a.mu.Unlock()
			if !signalled {
				signalled = true
				close(first)
			}
		}
	}()
	select { // дождаться первого буфера, чтобы звук и картинка стартовали вместе
	case <-first:
	case <-time.After(time.Second):
	}
	return nil
}

func (a *winAudio) Stop() {
	if !a.ok || a.stop == nil {
		return
	}
	close(a.stop)
	a.stop = nil
	a.mu.Lock()
	procWaveOutReset.Call(a.h) // помечает все буферы как отыгранные
	a.mu.Unlock()
	a.wg.Wait()
	procWaveOutReset.Call(a.h) // на случай, если горутина успела отправить ещё буфер
	hs := uintptr(unsafe.Sizeof(waveHdr{}))
	for i := range a.hdrs {
		if atomic.LoadUint32(&a.hdrs[i].flags)&whdrPrepared != 0 {
			procWaveOutUnprepareHeader.Call(a.h, uintptr(unsafe.Pointer(&a.hdrs[i])), hs)
		}
		a.hdrs[i] = waveHdr{}
	}
}

func (a *winAudio) Pause() {
	if a.ok {
		procWaveOutPause.Call(a.h)
	}
}

func (a *winAudio) Resume() {
	if a.ok {
		procWaveOutRestart.Call(a.h)
	}
}

func (a *winAudio) SetMute(m bool) {
	if !a.ok {
		return
	}
	v := uintptr(0xFFFFFFFF)
	if m {
		v = 0
	}
	procWaveOutSetVolume.Call(a.h, v)
}
