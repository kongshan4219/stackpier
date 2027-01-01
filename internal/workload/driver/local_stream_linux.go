package driver

import (
	"fmt"
	"os"
	"syscall"
)

func defaultLocalProcessIDs() (uid, gid int) {
	return os.Geteuid(), os.Getegid()
}

func localFileDeviceInode(path string) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return "", ErrLocalStreamChallengeFailed
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", ErrLocalStreamChallengeFailed
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), nil
}
