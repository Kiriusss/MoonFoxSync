package server

import "golang.org/x/sys/unix"

func localProofFS(fs *unix.Statfs_t) bool {
	switch unix.ByteSliceToString(fs.Fstypename[:]) {
	case "apfs", "zfs":
		return true
	}
	return false
}
