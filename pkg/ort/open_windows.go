package ort

import (
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Opens a DLL. One named by a path is opened by its whole path, so the DLLs it needs are found beside it.
func open(library string) (uintptr, error) {
	var flags uintptr
	if filepath.Base(library) != library {
		whole, err := filepath.Abs(library)
		if err != nil {
			return 0, err
		}
		library, flags = whole, windows.LOAD_WITH_ALTERED_SEARCH_PATH
	}
	handle, err := windows.LoadLibraryEx(library, 0, flags)
	return uintptr(handle), err
}

func symbol(handle uintptr, name string) (uintptr, error) {
	return windows.GetProcAddress(windows.Handle(handle), name)
}

// A file's path as the API reads one on Windows, wide characters ending in a zero.
func path(file string) (unsafe.Pointer, error) {
	at, err := windows.UTF16PtrFromString(file)
	return unsafe.Pointer(at), err
}
