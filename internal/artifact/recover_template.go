package artifact

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/google/uuid"
)

// RecoverTemplate uses the ordinary upload journal and snapshot transaction.
// Re-check the new-name requirement under the upload gate. A disaster recovery
// operation can never replace an existing template, even an empty one.
func (p *Projects) RecoverTemplate(ctx context.Context, name, backupID, manifestDigest string, entries []Entry, open func(string) (io.ReadCloser, error)) (string, error) {
	release, err := p.acquire(name)
	if err != nil {
		return "", err
	}
	defer release()
	preview, initial, err := p.uploadPreview(ctx, name)
	if err != nil {
		return "", err
	}
	if preview.Token == "" || preview.Confirm || initial.Work.ID != "" {
		return "", conflict("template_in_use")
	}
	m := uploadManifest{Name: name, Token: preview.Token}
	next := 0
	for _, entry := range entries {
		e := uploadEntry{Path: entry.Path, Type: entry.Type}
		if e.Type == "file" {
			idx := next
			e.Index = &idx
			next++
		}
		m.Entries = append(m.Entries, e)
	}
	item, err := p.receiveUpload(ctx, m, func(stage string, _ map[string]string) error {
		remaining := p.max
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			target := filepath.Join(stage, filepath.FromSlash(e.Path))
			if e.Type == "directory" {
				if err := os.Mkdir(target, 0700); err != nil {
					return err
				}
				continue
			}
			f, err := open(e.Path)
			if err != nil {
				return err
			}
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				f.Close()
				return err
			}
			hash := sha256.New()
			n, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(f, remaining+1))
			if err = errors.Join(err, f.Close(), out.Chmod(os.FileMode(e.Mode&0777)), out.Sync(), out.Close()); err != nil {
				return err
			}
			if n > remaining || hex.EncodeToString(hash.Sum(nil)) != e.SHA {
				return conflict("snapshot_damaged")
			}
			remaining -= n
		}
		for _, e := range slices.Backward(entries) {
			if e.Type != "directory" {
				continue
			}
			dir := filepath.Join(stage, filepath.FromSlash(e.Path))
			if err := os.Chmod(dir, os.FileMode(e.Mode&0777)); err != nil {
				return err
			}
			if err := syncDirectory(dir); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	err = p.register(ctx, name, uuid.NewString(), func(tx *sql.Tx, result string) error {
		if result != "registered" {
			return stale()
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO backup_recovered_templates(template_id,backup_id,manifest_digest) VALUES(?,?,?)`, item.ID, backupID, manifestDigest)
		return err
	})
	return item.ID, err
}
