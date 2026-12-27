package server

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/pkg/sftp"
)

// The random path is associated with one operation, and its identity is
// recorded only after successful exclusive creation. Never sweep by prefix.
type fileStage struct{ Dir, Parent, Identity string }

func validStageIdentity(stamp string) bool {
	parts := strings.Split(stamp, ":")
	if len(parts) != 5 || parts[0] == "" || parts[1] == "" || parts[2] != "0" || parts[4] != "directory" {
		return false
	}
	mode, err := strconv.ParseUint(parts[3], 8, 12)
	// A directory below a setgid parent may inherit the setgid bit. Its
	// access bits still have to be private to root.
	return err == nil && mode&0777 == 0700
}

func (f *fileSession) verifyStage(stage *fileStage) error {
	if stage == nil || !validStageIdentity(stage.Identity) {
		return fileConflict()
	}
	parent, _, err := f.checkedParent(stage.Dir)
	if err != nil {
		return err
	}
	if parent != stage.Parent {
		return fileConflict()
	}
	stamp, err := f.command("stat -c '%d:%i:%u:%a:%F' --", stage.Dir)
	if err != nil {
		return err
	}
	if stamp != stage.Identity {
		return fileConflict()
	}
	return nil
}

func (f *fileSession) cleanup(stage *fileStage) error {
	// The upload's HTTP context/SFTP channel may have already disappeared.
	// Join the original transfer first, then use a fresh bounded connection;
	// caller retains the file gate and server observation until this returns.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(f.ctx), 15*time.Second)
	defer cancel()
	client, ok := f.service.exec.(interface {
		WithSFTP(context.Context, remote.Target, func(*sftp.Client) error) error
	})
	if !ok {
		return errors.New("SFTP unavailable")
	}
	copy := *f
	copy.ctx = ctx
	return client.WithSFTP(ctx, f.target, func(c *sftp.Client) error {
		copy.Client = c
		parent, _, err := copy.checkedParent(stage.Dir)
		if err != nil {
			return err
		}
		if parent != stage.Parent {
			return fileConflict()
		}
		_, err = copy.Lstat(stage.Dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		stamp, err := copy.command("stat -c '%d:%i:%u:%a:%F' --", stage.Dir)
		if err != nil {
			return err
		}
		if !validStageIdentity(stage.Identity) || stamp != stage.Identity {
			return fileConflict()
		}
		if err = copy.checkTree(stage.Dir); err != nil {
			return err
		}
		_, err = copy.command("rm -r --one-file-system --", stage.Dir)
		return err
	})
}

func (o *fileOperations) noteStage(id string, stage *fileStage) {
	o.Lock()
	defer o.Unlock()
	p, ok := o.items[id]
	if !ok {
		return
	}
	p.stage = stage
	p.CleanupPath = stage.Dir
	o.items[id] = p
}
func (o *fileOperations) pending(server, identity string) (filePlan, bool) {
	o.Lock()
	defer o.Unlock()
	for _, p := range o.items {
		if p.server == server && p.identity == identity && p.Status != "running" && p.stage != nil && p.stage.Identity != "" {
			return p, true
		}
	}
	return filePlan{}, false
}
func (o *fileOperations) cleared(id string, stage *fileStage) {
	o.Lock()
	defer o.Unlock()
	p, ok := o.items[id]
	if ok && p.stage != nil && *p.stage == *stage {
		p.stage = nil
		p.CleanupPath = ""
		p.expires = time.Now().Add(5 * time.Minute)
		o.items[id] = p
	}
}
func (f *fileSession) retryCleanup(p filePlan) {
	if p.stage == nil || p.identity != f.identity() {
		return
	}
	unlock, err := f.admit(p)
	if err != nil {
		return
	}
	defer unlock()
	if f.cleanupReceipt(p.OperationID, p.stage) == nil {
		f.service.files.cleared(p.OperationID, p.stage)
	}
}

func (f *fileSession) cleanupReceipt(id string, stage *fileStage) error {
	if err := f.cleanup(stage); err != nil {
		return err
	}
	return f.service.clearStage(id)
}
