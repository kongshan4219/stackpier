package driver

import (
	"os"
)

func defaultLocalProcessIDs() (uid, gid int) {
	return -1, -1
}

func localFileDeviceInode(path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return "", ErrLocalStreamChallengeFailed
	}
	// Windows cannot match POSIX stat -c '%d:%i' against Linux hosts; returning
	// "" ensures cross-OS local direct reads are rejected unless explicitly
	// verified on Linux.
	return "", ErrLocalStreamChallengeFailed
}
