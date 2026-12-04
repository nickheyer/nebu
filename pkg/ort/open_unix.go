//go:build !windows

package ort

import (
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
)

func open(library string) (uintptr, error) {
	return purego.Dlopen(library, purego.RTLD_NOW|purego.RTLD_GLOBAL)
}

func symbol(handle uintptr, name string) (uintptr, error) {
	return purego.Dlsym(handle, name)
}

// A file's path as the API reads one, bytes ending in a zero.
func path(file string) (unsafe.Pointer, error) {
	at, err := syscall.BytePtrFromString(file)
	return unsafe.Pointer(at), err
}
