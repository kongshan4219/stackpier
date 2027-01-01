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
	return localPathDeviceInode(path, false)
}

func localPathDeviceInode(path string, wantFIFO bool) (string, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return "", ErrLocalStreamChallengeFailed
	}
	if wantFIFO {
		if fi.Mode()&os.ModeType != os.ModeNamedPipe {
			return "", ErrLocalStreamChallengeFailed
		}
	} else if !fi.Mode().IsRegular() {
		return "", ErrLocalStreamChallengeFailed
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return "", ErrLocalStreamChallengeFailed
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), nil
}

func openLocalFIFORead(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || fi.Mode()&os.ModeType != os.ModeNamedPipe {
		_ = f.Close()
		return nil, ErrLocalStreamChallengeFailed
	}
	return f, nil
}

func unblockLocalFIFO(path string) {
	f, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err == nil {
		_ = f.Close()
	}
}
