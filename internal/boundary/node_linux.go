package boundary

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func inspect(path string) (node, error) {
	var st unix.Statx_t
	const fields = unix.STATX_TYPE | unix.STATX_INO | unix.STATX_NLINK
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, fields|unix.STATX_BTIME|unix.STATX_MNT_ID, &st); err != nil {
		return node{}, err
	}
	dir := st.Mode&unix.S_IFMT == unix.S_IFDIR
	if st.Mask&fields != fields || !dir && (st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1) {
		return node{}, errUnsafe
	}
	// Include birth time when supported to catch inode reuse after removal.
	id := fmt.Sprintf("%x:%x:%x:%x:%x", st.Dev_major, st.Dev_minor, st.Ino, st.Btime.Sec, st.Btime.Nsec)
	return node{id, dir, st.Mnt_id}, nil
}
