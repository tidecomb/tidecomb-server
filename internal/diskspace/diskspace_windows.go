//go:build windows

package diskspace

import "golang.org/x/sys/windows"

// free_ implements Free for Windows via GetDiskFreeSpaceEx.
func free_(path string) (free, total uint64, err error) {
	var freeAvail, totalBytes, totalFree uint64
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, err
	}
	if err := windows.GetDiskFreeSpaceEx(p, &freeAvail, &totalBytes, &totalFree); err != nil {
		return 0, 0, err
	}
	return freeAvail, totalBytes, nil
}
