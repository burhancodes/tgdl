package fsutil

import (
	"syscall"
)

type DiskStats struct {
	Total uint64
	Free  uint64
}

var StatfsFunc = SyscallStatfs

var StatfsFreeFunc = SyscallStatfsFree

func SyscallStatfs(path string) (DiskStats, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return DiskStats{}, err
	}
	bsize := uint64(stat.Bsize)
	return DiskStats{
		Total: stat.Blocks * bsize,
		Free:  stat.Bavail * bsize,
	}, nil
}

func DiskSpace(path string) (DiskStats, error) {
	return StatfsFunc(path)
}

func SyscallStatfsFree(path string) (uint64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}

func FreeDiskSpace(path string) (uint64, error) {
	return StatfsFreeFunc(path)
}
