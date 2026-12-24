package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"

	"github.com/google/uuid"
)

// downloadArchive keeps the existing archive format, but sends only the
// selected member through a verified sequential scan. Recovery still uses
// readObject's extraction path and its existing space/validation guards.
func (l *Library) downloadArchive(ctx context.Context, r *Record, o Object, target DownloadTarget, begin func(DownloadTarget) io.Writer) (err error) {
	holder := uuid.NewString()
	if err = l.hold(ctx, "download", holder, r.ID, o.ID); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, l.release("download", holder)) }()
	dir, err := l.objectDirectory(o)
	if err != nil {
		return err
	}

	var raw *downloadTailWriter
	var gz *gzip.Writer
	var tw *tar.Writer
	// The full compressed digest has already been verified before this
	// callback. Recheck the selected manifest against the token target.
	visitor := &archiveVisitor{
		manifest: func(m *manifest) error {
			actual, e := resolveDownloadTarget(r.ID, m.Entries)
			if e != nil {
				return e
			}
			if actual != target {
				return incompatibleLibrary("source_unverified")
			}
			if target.Format == DownloadFormatRaw && target.SizeBytes == 0 {
				// A zero-length response must not start before verification.
				return nil
			}
			dst := begin(actual)
			if dst == nil {
				return invalidLibrary("download")
			}
			stream := &contextWriter{ctx: ctx, w: dst}
			if actual.Format == DownloadFormatRaw {
				raw = &downloadTailWriter{dst: stream}
			} else {
				gz = gzip.NewWriter(stream)
				tw = tar.NewWriter(gz)
			}
			return nil
		},
		entry: func(e Entry) (io.Writer, error) {
			if target.Format == DownloadFormatRaw {
				if raw == nil {
					return io.Discard, nil
				}
				return raw, nil
			}
			mode := int64(e.Mode & 0o777)
			header := &tar.Header{Name: e.Path, Mode: mode, Size: e.Size, Typeflag: tar.TypeReg}
			if e.Type == "directory" {
				header.Name += "/"
				header.Typeflag = tar.TypeDir
				if header.Mode == 0 {
					header.Mode = 0o700
				}
			} else if header.Mode == 0 {
				header.Mode = 0o600
			}
			if err := tw.WriteHeader(header); err != nil {
				return nil, err
			}
			return tw, nil
		},
	}
	if _, err = l.scanArchive(ctx, dir, o, r.ID, "", visitor); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if raw != nil {
		return raw.finish()
	}
	if target.Format == DownloadFormatRaw {
		if begin(target) == nil {
			return invalidLibrary("download")
		}
		return nil
	}
	if err = tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// HTTP raw downloads advertise the exact Content-Length. Holding back one
// byte until ALL archive checks succeed prevents a malformed or changed
// archive from appearing complete if a later member or trailer is invalid.
type downloadTailWriter struct {
	dst     io.Writer
	tail    byte
	pending bool
}

func (w *downloadTailWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.pending {
		if err := w.finish(); err != nil {
			return 0, err
		}
	}
	n, err := w.dst.Write(p[:len(p)-1])
	if err != nil {
		return n, err
	}
	if n != len(p)-1 {
		return n, io.ErrShortWrite
	}
	w.tail, w.pending = p[len(p)-1], true
	return len(p), nil
}
func (w *downloadTailWriter) finish() error {
	if !w.pending {
		return nil
	}
	n, err := w.dst.Write([]byte{w.tail})
	if err != nil {
		return err
	}
	if n != 1 {
		return io.ErrShortWrite
	}
	w.pending = false
	return nil
}
