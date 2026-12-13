package macapp

import (
	"os"
	"syscall"
	"unsafe"
)

// os/exec cannot ask Darwin to suspend a new image before its first
// instruction. Use libSystem's public spawn.h API, with the same dynamic
// imports and syscall bridge as x/sys/unix so the core still builds without
// cgo. Attributes and file actions are opaque pointers on Darwin.
const (
	setSigDefault  = 0x0004 // POSIX_SPAWN_SETSIGDEF
	setSigMask     = 0x0008 // POSIX_SPAWN_SETSIGMASK
	startSuspended = 0x0080 // POSIX_SPAWN_START_SUSPENDED
	cloexecDefault = 0x4000 // POSIX_SPAWN_CLOEXEC_DEFAULT
)

func spawnSuspended(args []string, stdout *os.File) (*os.Process, error) {
	argv, err := syscall.SlicePtrFromStrings(args)
	if err != nil {
		return nil, err
	}
	env, err := syscall.SlicePtrFromStrings(os.Environ())
	if err != nil {
		return nil, err
	}
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return nil, err
	}
	defer null.Close()

	var attr, actions uintptr
	if err := spawnCall(attrInit, &attr, 0, 0); err != nil {
		return nil, err
	}
	defer spawnCall(attrDestroy, &attr, 0, 0)
	if err := spawnCall(attrSetflags, &attr, startSuspended|cloexecDefault|setSigDefault|setSigMask, 0); err != nil {
		return nil, err
	}
	// Darwin sigset_t is uint32. Start with an empty mask and restore
	// default dispositions, matching the native restart handoff.
	var none uint32
	all := ^uint32(0)
	if err := spawnSignals(attrSetSigMask, &attr, &none); err != nil {
		return nil, err
	}
	if err := spawnSignals(attrSetSigDefault, &attr, &all); err != nil {
		return nil, err
	}
	if err := spawnCall(actionsInit, &actions, 0, 0); err != nil {
		return nil, err
	}
	defer spawnCall(actionsDestroy, &actions, 0, 0)
	for fd, file := range []*os.File{null, stdout, null} {
		if err := spawnCall(actionsDup2, &actions, file.Fd(), uintptr(fd)); err != nil {
			return nil, err
		}
	}

	var pid int32
	code, _, _ := callLibc(spawn, uintptr(unsafe.Pointer(&pid)), uintptr(unsafe.Pointer(argv[0])),
		uintptr(unsafe.Pointer(&actions)), uintptr(unsafe.Pointer(&attr)),
		uintptr(unsafe.Pointer(&argv[0])), uintptr(unsafe.Pointer(&env[0])))
	if code != 0 {
		return nil, syscall.Errno(code)
	}
	return os.FindProcess(int(pid))
}

// The posix_spawn family returns error numbers directly.
func spawnCall(fn uintptr, object *uintptr, a, b uintptr) error {
	code, _, _ := callLibc(fn, uintptr(unsafe.Pointer(object)), a, b, 0, 0, 0)
	if code != 0 {
		return syscall.Errno(code)
	}
	return nil
}

func spawnSignals(fn uintptr, attr *uintptr, signals *uint32) error {
	code, _, _ := callLibc(fn, uintptr(unsafe.Pointer(attr)), uintptr(unsafe.Pointer(signals)), 0, 0, 0, 0)
	if code != 0 {
		return syscall.Errno(code)
	}
	return nil
}

//go:linkname callLibc syscall.syscall6
//go:uintptrescapes
func callLibc(fn, a, b, c, d, e, f uintptr) (uintptr, uintptr, syscall.Errno)

var attrSetSigMask, attrSetSigDefault uintptr
var spawn, attrInit, attrDestroy, attrSetflags, actionsInit, actionsDestroy, actionsDup2 uintptr

//go:cgo_import_dynamic libc_posix_spawn posix_spawn "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_init posix_spawnattr_init "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_destroy posix_spawnattr_destroy "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_setflags posix_spawnattr_setflags "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawn_file_actions_init posix_spawn_file_actions_init "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawn_file_actions_destroy posix_spawn_file_actions_destroy "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawn_file_actions_adddup2 posix_spawn_file_actions_adddup2 "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_setsigmask posix_spawnattr_setsigmask "/usr/lib/libSystem.B.dylib"
//go:cgo_import_dynamic libc_posix_spawnattr_setsigdefault posix_spawnattr_setsigdefault "/usr/lib/libSystem.B.dylib"
