package sandbox

import (
	"io/fs"
	"syscall"
)

func statID(info fs.FileInfo) fileID {
	id := fileID{size: info.Size(), mode: info.Mode(), mtime: info.ModTime().UnixNano()}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		id.ctime = st.Ctimespec.Nano()
		id.ino = st.Ino
	}
	return id
}
