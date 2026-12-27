package server

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// File-staging receipts are private operational state, separate from business
// backups and the store's versioned tables. They contain only paths and
// non-secret identity fingerprints, never content or SSH credentials.
type stageReceipt struct {
	OperationID, Server, ServerIdentity, Scope string
	Stage                                      fileStage
}

func (s *Service) ConfigureFileStaging(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("file staging receipt directory must be private")
	}
	s.fileStagingDir = dir
	return nil
}

func validReceipt(r stageReceipt) bool {
	_, err := uuid.Parse(r.OperationID)
	if err != nil || r.Server == "" || len(r.ServerIdentity) != 64 || len(r.Stage.Parent) != 64 || !validFilePath(r.Stage.Dir) || r.Stage.Dir == "/" {
		return false
	}
	name := path.Base(r.Stage.Dir)
	suffix, ok := strings.CutPrefix(name, ".stackpier-")
	if !ok {
		return false
	}
	_, err = uuid.Parse(suffix)
	return err == nil && (r.Stage.Identity == "" || validStageIdentity(r.Stage.Identity))
}
func (s *Service) recordStage(r stageReceipt) error {
	if s.fileStagingDir == "" {
		return nil
	} // service-only tests; production configures it at startup
	if !validReceipt(r) {
		return fileConflict()
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.fileStagingDir, ".receipt-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(s.fileStagingDir, r.OperationID+".json")); err != nil {
		return err
	}
	return syncReceiptDir(s.fileStagingDir)
}
func syncReceiptDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
func (s *Service) clearStage(id string) error {
	if s.fileStagingDir == "" {
		return nil
	}
	if _, err := uuid.Parse(id); err != nil {
		return err
	}
	err := os.Remove(filepath.Join(s.fileStagingDir, id+".json"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return syncReceiptDir(s.fileStagingDir)
}
func (s *Service) outstandingStages(server, identity string) []filePlan {
	if s.fileStagingDir == "" {
		return nil
	}
	entries, err := os.ReadDir(s.fileStagingDir)
	if err != nil {
		return nil
	}
	var out []filePlan
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		f, err := os.Open(filepath.Join(s.fileStagingDir, e.Name()))
		if err != nil {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(f, 16384))
		f.Close()
		if err != nil || len(data) >= 16384 {
			continue
		}
		var r stageReceipt
		if json.Unmarshal(data, &r) != nil || !validReceipt(r) || r.OperationID+".json" != e.Name() || r.Server != server || r.ServerIdentity != identity {
			continue
		}
		if s.files.running(r.OperationID) {
			continue
		}
		stage := r.Stage
		out = append(out, filePlan{OperationID: r.OperationID, server: r.Server, identity: r.ServerIdentity, scope: r.Scope, stage: &stage, CleanupPath: stage.Dir})
	}
	return out
}
func (o *fileOperations) running(id string) bool {
	o.Lock()
	defer o.Unlock()
	return o.items[id].Status == "running"
}
func (f *fileSession) recordStage(stage *fileStage) error {
	return f.service.recordStage(stageReceipt{OperationID: f.operationID, Server: f.srv.ID, ServerIdentity: f.identity(), Scope: f.operationScope, Stage: *stage})
}
