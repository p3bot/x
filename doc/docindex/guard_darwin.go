package docindex

import "syscall"

// classifyNonLocal names the filesystem of dir when WAL is unsafe on it. macOS
// reports a filesystem by name. A directory that cannot be read is not refused.
func classifyNonLocal(dir string) string {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return ""
	}
	name := make([]byte, 0, len(st.Fstypename))
	for _, c := range st.Fstypename {
		if c == 0 {
			break
		}
		name = append(name, byte(c))
	}
	switch string(name) {
	case "nfs":
		return "NFS"
	case "smbfs":
		return "SMB"
	case "webdav":
		return "WebDAV"
	case "afpfs":
		return "AFP"
	case "osxfuse", "macfuse":
		return "FUSE"
	}
	return ""
}
