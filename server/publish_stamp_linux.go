package server

import "golang.org/x/sys/unix"

func localProofFS(fs *unix.Statfs_t) bool {
	const zfsSuperMagic = 0x2fc12fc1 // OpenZFS Linux ZFS_SUPER_MAGIC
	switch uint32(fs.Type) {
	case zfsSuperMagic, unix.EXT4_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.TMPFS_MAGIC:
		return true
	}
	return false
}
