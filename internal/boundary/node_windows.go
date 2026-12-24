package boundary

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

func inspect(path string) (node, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return node{}, err
	}
	const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE
	const flags = windows.FILE_FLAG_OPEN_REPARSE_POINT | windows.FILE_FLAG_BACKUP_SEMANTICS
	h, err := windows.CreateFile(p, 0, share, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return node{}, err
	}
	defer windows.CloseHandle(h)
	var st windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &st); err != nil {
		return node{}, err
	}
	dir := st.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	if st.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || !dir && st.NumberOfLinks != 1 {
		return node{}, errUnsafe
	}
	id := fmt.Sprintf("%x:%x:%x", st.VolumeSerialNumber, st.FileIndexHigh, st.FileIndexLow)
	return node{id, dir, uint64(st.VolumeSerialNumber)}, nil
}

func tryLock(f *os.File) error {
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_FAIL_IMMEDIATELY|windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &windows.Overlapped{})
	if err == windows.ERROR_LOCK_VIOLATION {
		return ErrBusy
	}
	return err
}
