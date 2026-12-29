package main

import (
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// What differs between systems. system_unix.go has the same functions, and says
// what they are for.

var (
	kernel32              = syscall.NewLazyDLL("kernel32.dll")
	lockFileEx            = kernel32.NewProc("LockFileEx")
	getDiskFreeSpaceEx    = kernel32.NewProc("GetDiskFreeSpaceExW")
	setConsoleMode        = kernel32.NewProc("SetConsoleMode")
	getConsoleProcessList = kernel32.NewProc("GetConsoleProcessList")
)

func lockFile(f *os.File) bool {
	const exclusive, failAtOnce = 2, 1
	// Windows also keeps others from reading what is locked, and pg_restore has
	// to read the file. So the lock is on a byte far behind its end.
	at := syscall.Overlapped{Offset: math.MaxUint32, OffsetHigh: math.MaxInt32}
	ok, _, _ := lockFileEx.Call(f.Fd(), exclusive|failAtOnce, 0, 1, 0, uintptr(unsafe.Pointer(&at)))
	return ok != 0
}

// allowGaps makes the file sparse. Otherwise the first write near its end waits
// until Windows has filled everything before it with zeros. File systems that
// cannot do it are only slower.
func allowGaps(f *os.File) {
	const setSparse = 0x900c4
	var n uint32
	_ = syscall.DeviceIoControl(syscall.Handle(f.Fd()), setSparse, nil, 0, nil, 0, &n, nil)
}

// renameOpen closes the file first, because Windows does not rename open files.
// A virus scanner may open it just then, so it tries for a while.
func renameOpen(f *os.File, to string) error {
	f.Close()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if err := os.Rename(f.Name(), to); err == nil || time.Now().After(end) {
			return err
		}
	}
}

func removeOpen(f *os.File) {
	f.Close()
	os.Remove(f.Name())
}

func freeSpace(dir string) (int64, bool) {
	name, err := syscall.UTF16PtrFromString(dir)
	if err != nil {
		return 0, false
	}
	var free uint64
	ok, _, _ := getDiskFreeSpaceEx.Call(uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(&free)), 0, 0)
	return int64(min(free, math.MaxInt64)), ok != 0
}

// allowedName refuses devices such as NUL, and a: in a name, which would write
// to a hidden part of the file.
func allowedName(name string) bool {
	return filepath.IsLocal(name) && !strings.ContainsAny(name, `<>:"|?*`) && !strings.HasSuffix(name, ".") && !strings.HasSuffix(name, " ")
}

func stopWithChildren(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		return exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
	}
}

func openCommand(file string) *exec.Cmd {
	return exec.Command("rundll32", "url.dll,FileProtocolHandler", file)
}

func showCommand(path string) *exec.Cmd {
	cmd := exec.Command("explorer")
	// Explorer wants the quotes after the comma. A path cannot contain any.
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `explorer /select,"` + path + `"`}
	return cmd
}

func canRedraw(f *os.File) bool {
	const controlCodes = 4
	var mode uint32
	if syscall.GetConsoleMode(syscall.Handle(f.Fd()), &mode) != nil {
		return false
	}
	ok, _, _ := setConsoleMode.Call(f.Fd(), uintptr(mode|controlCodes))
	return ok != 0
}

// doubleClicked is true when nothing else uses the console window, so that it
// closes when edl ends.
func doubleClicked() bool {
	var ids [2]uint32
	n, _, _ := getConsoleProcessList.Call(uintptr(unsafe.Pointer(&ids[0])), uintptr(len(ids)))
	return n == 1
}
