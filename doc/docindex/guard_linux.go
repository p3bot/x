package docindex

import "syscall"

// classifyNonLocal names the filesystem of dir when WAL is unsafe on it, since
// a network or FUSE mount can separate the database from its -wal and -shm
// files or lack a real fsync. A directory that cannot be read is not refused.
func classifyNonLocal(dir string) string {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return ""
	}
	// The magic is 32 bits, and Type is signed and narrower on some arches.
	switch uint32(st.Type) {
	case 0x6969:
		return "NFS"
	case 0xFF534D42:
		return "CIFS/SMB"
	case 0x517B:
		return "SMB"
	case 0xFE534D42:
		return "SMB2"
	case 0x65735546:
		return "FUSE"
	}
	return ""
}
