//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

// diskStat 在 Windows 上用 GetDiskFreeSpaceExW，给上传的空间检查提供真实余量。
// 返回值单位是字节：total=磁盘总容量，free=当前用户可用空间。
func diskStat(path string) (total, free uint64) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0
	}
	var avail, totalBytes, totalFree uint64
	r, _, _ := syscall.NewLazyDLL("kernel32.dll").NewProc("GetDiskFreeSpaceExW").Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&avail)),
		uintptr(unsafe.Pointer(&totalBytes)),
		uintptr(unsafe.Pointer(&totalFree)),
	)
	if r == 0 {
		return 0, 0
	}
	return totalBytes, avail
}
