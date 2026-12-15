package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/google/uuid"
)

func validStoreID(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil && id == u.String()
}

// BackupStoreID returns "" only when no use was recorded. A corrupt marker,
// an inaccessible directory or a missing backup disk never clears the guard.
func (c Config) BackupStoreID() (string, error) {
	if !filepath.IsAbs(c.DataDir) {
		return "", errors.New("invalid data_dir for backup marker")
	}
	path := filepath.Join(c.DataDir, BackupUsageFile)
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || !st.Mode().IsRegular() || st.Size() != 36 {
		return "", errors.New("invalid backup usage marker")
	}
	b, err := os.ReadFile(path)
	if err != nil || !validStoreID(string(b)) {
		return "", errors.New("unreadable backup usage marker")
	}
	return string(b), nil
}

// MarkBackupUsed precedes admission of the first business write. Publishing
// by link leaves another writer's binding intact, even across processes.
func (c Config) MarkBackupUsed(storeID string) error {
	if !validStoreID(storeID) {
		return errors.New("invalid backup store ID")
	}
	current, err := c.BackupStoreID()
	if err != nil {
		return err
	}
	if current == "" {
		path := filepath.Join(c.DataDir, BackupUsageFile)
		if err = writeFileAtomic(path, []byte(storeID), 0600); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		current, err = c.BackupStoreID()
	}
	if err != nil || current != storeID {
		return errors.New("backup store ID differs from usage marker")
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(c.DataDir)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
