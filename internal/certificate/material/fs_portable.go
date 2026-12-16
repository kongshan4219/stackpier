//go:build !linux && !windows

package material

import "os"

func identity(f *os.File, mode os.FileMode, base bool, _ owner) (string, error) {
	st, err := f.Stat()
	if err != nil || (!base && st.Mode() != mode) {
		return "", ErrConflict
	}
	return f.Name(), nil
}
