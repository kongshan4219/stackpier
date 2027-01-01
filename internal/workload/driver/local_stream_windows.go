package driver

import (
	"os"
)

func defaultLocalProcessIDs() (uid, gid int) {
	return -1, -1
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
	// Windows cannot match POSIX stat -c '%d:%i' against Linux hosts; returning
	// "" ensures cross-OS local direct reads are rejected unless explicitly
	// verified on Linux.
	return "", ErrLocalStreamChallengeFailed
}

func openLocalFIFORead(_ string) (*os.File, error) {
	return nil, ErrLocalStreamChallengeFailed
}

func unblockLocalFIFO(_ string) {}
