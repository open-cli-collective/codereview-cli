package llmlifecycle

import (
	"runtime"
	"unsafe"

	"golang.org/x/sys/unix"
)

// F_GETPATH returns the spelling stored on the volume. EvalSymlinks alone
// preserves caller casing on case-insensitive macOS filesystems.
func existingTaskRoot(path string) (string, error) {
	fd, err := unix.Open(path, unix.O_EVTONLY|unix.O_CLOEXEC|unix.O_DIRECTORY, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = unix.Close(fd) }()
	var buf [unix.PathMax]byte
	// The libSystem wrapper takes an integer argument. Pin the buffer
	// while F_GETPATH uses its address and never retain the address.
	var pin runtime.Pinner
	pin.Pin(&buf[0])
	defer pin.Unpin()
	// #nosec G103 -- F_GETPATH writes at most PathMax bytes into the pinned array.
	if _, err := unix.FcntlInt(uintptr(fd), unix.F_GETPATH, int(uintptr(unsafe.Pointer(&buf[0])))); err != nil {
		return "", err
	}
	return unix.ByteSliceToString(buf[:]), nil
}
