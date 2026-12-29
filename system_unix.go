//go:build unix

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
)

// What differs between systems. system_windows.go has the same functions.

// lockFile reports whether this edl is the only one that uses the file. The
// lock ends when the file is closed.
func lockFile(f *os.File) bool {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
}

// allowGaps prepares a file for writing at the end first.
func allowGaps(*os.File) {}

// renameOpen gives a file that is still open its final name.
func renameOpen(f *os.File, to string) error { return os.Rename(f.Name(), to) }

// removeOpen removes a file that is still open.
func removeOpen(f *os.File) { os.Remove(f.Name()) }

func freeSpace(dir string) (int64, bool) {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0, false
	}
	return int64(uint64(st.Bavail) * uint64(st.Bsize)), true
}

// allowedName reports whether the system can use a name that safeName accepts.
func allowedName(string) bool { return true }

// stopWithChildren makes a timeout or Ctrl+C also stop what the command started.
func stopWithChildren(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
}

func opener() string {
	if runtime.GOOS == "darwin" {
		return "open"
	}
	return "xdg-open"
}

func openCommand(file string) *exec.Cmd { return exec.Command(opener(), file) }

func showCommand(path string) *exec.Cmd {
	if runtime.GOOS == "darwin" {
		return exec.Command("open", "-R", path)
	}
	return exec.Command(opener(), filepath.Dir(path))
}

// canRedraw reports whether a terminal can replace the progress line.
func canRedraw(*os.File) bool { return true }

// doubleClicked reports whether edl was started from the file manager.
func doubleClicked() bool { return false }
