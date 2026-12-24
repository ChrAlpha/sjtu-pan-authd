//go:build unix && !linux

package boundary

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func inspect(path string) (node, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return node{}, err
	}
	dir := st.Mode&unix.S_IFMT == unix.S_IFDIR
	if !dir && (st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1) {
		return node{}, errUnsafe
	}
	return node{fmt.Sprintf("%x:%x", st.Dev, st.Ino), dir, uint64(st.Dev)}, nil
}
