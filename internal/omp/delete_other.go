//go:build !linux

package omp

import "golang.org/x/sys/unix"

const deletionDirectoryOpenFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC

func openDeletionLeaf(parentFD int, base string) (int, error) {
	// Without O_PATH, avoid opening known special files. Use nonblocking,
	// no-follow flags in case the leaf changes before open; the caller checks
	// the type of the opened inode again.
	var stat unix.Stat_t
	if err := unix.Fstatat(parentFD, base, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return -1, err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return -1, unix.EINVAL
	}
	return unix.Openat(parentFD, base, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
}
