package driver

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
)

// ErrLocalStreamChallengeFailed indicates the host could not be proven to be
// the same local filesystem as the SSH target; callers must abort local direct
// reads immediately.
var ErrLocalStreamChallengeFailed = errors.New("local stream challenge verification failed")

var localProcessIDs = defaultLocalProcessIDs

// GenerateLocalStreamChallenge returns a cryptographically random 32-byte hex
// challenge token written over SSH before checking local filesystem identity.
func GenerateLocalStreamChallenge() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// VerifyLocalChallengeFile opens probePath without following symlinks and
// verifies its exact content matches the challenge written over SSH.
func VerifyLocalChallengeFile(probePath, expectedChallenge string) error {
	if expectedChallenge == "" || !filepath.IsAbs(probePath) {
		return ErrLocalStreamChallengeFailed
	}
	st, err := os.Lstat(probePath)
	if err != nil || !st.Mode().IsRegular() {
		return ErrLocalStreamChallengeFailed
	}
	data, err := os.ReadFile(probePath)
	if err != nil {
		return ErrLocalStreamChallengeFailed
	}
	if !bytes.Equal(bytes.TrimSpace(data), []byte(expectedChallenge)) {
		return ErrLocalStreamChallengeFailed
	}
	return nil
}

// VerifyLocalChallengeFileWithIdentity additionally verifies that the local
// probe file matches the exact POSIX device:inode reported over SSH.
func VerifyLocalChallengeFileWithIdentity(probePath, expectedChallenge, remoteDevInode string) error {
	if err := VerifyLocalChallengeFile(probePath, expectedChallenge); err != nil {
		return err
	}
	if remoteDevInode == "" {
		return ErrLocalStreamChallengeFailed
	}
	localID, err := localFileDeviceInode(probePath)
	if err != nil || localID != remoteDevInode {
		return ErrLocalStreamChallengeFailed
	}
	return nil
}
