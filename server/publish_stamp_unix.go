//go:build linux || darwin

package server

import (
	"os"

	"golang.org/x/sys/unix"
)

func proofDevice(path string) (uint64, bool) {
	var st unix.Stat_t
	var fs unix.Statfs_t
	if unix.Stat(path, &st) != nil || unix.Statfs(path, &fs) != nil || !localProofFS(&fs) {
		return 0, false
	}
	return uint64(st.Dev), true
}

func proofStamp(path string, file *os.File) (chunkStamp, bool) {
	var st unix.Stat_t
	var err error
	if file == nil {
		err = unix.Lstat(path, &st)
	} else {
		err = unix.Fstat(int(file.Fd()), &st)
	}
	if err != nil || uint32(st.Mode)&unix.S_IFMT != unix.S_IFREG {
		return chunkStamp{}, false
	}
	return chunkStamp{uint64(st.Dev), uint64(st.Ino), st.Size, int64(st.Ctim.Sec), int64(st.Ctim.Nsec), int64(st.Mtim.Sec), int64(st.Mtim.Nsec)}, true
}
