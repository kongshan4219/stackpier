package driver

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/remote"
)

type BackupCommand struct {
	Protocol       int               `json:"protocol"`
	Action         string            `json:"action"`
	AttemptID      string            `json:"attempt_id"`
	RequestID      string            `json:"request_id"`
	Dir            string            `json:"dir"`
	Identity       ProjectIdentity   `json:"identity"`
	ApprovalDigest string            `json:"approval_digest"`
	ReleaseTask    string            `json:"release_task"`
	Release        *Release          `json:"release,omitempty"`
	EnvSHA         string            `json:"env_sha,omitempty"`
	Version        int64             `json:"version"`
	Revision       int               `json:"revision"`
	Method         any               `json:"method,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	ComposeProject string            `json:"compose_project,omitempty"`
	ManifestDigest string            `json:"manifest_digest,omitempty"`
	Index          int               `json:"index,omitempty"`
	BackupID       string            `json:"backup_id,omitempty"`
	Size           int64             `json:"-"`
	SHA            string            `json:"-"`
}

type BackupResult struct {
	Protocol       int    `json:"protocol"`
	Action         string `json:"action"`
	AttemptID      string `json:"attempt_id"`
	RequestID      string `json:"request_id"`
	Status         string `json:"status"`
	ManifestDigest string `json:"manifest_digest"`
	Length         int64  `json:"length"`
	SHA            string `json:"sha256"`
	Reason         string `json:"reason"`
}

//go:embed backup_remote.py
var backupPython string

var errInvalidBackupFrame = errors.New("invalid backup response")

func backupDigest(value string) bool {
	if len(value) != 64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func (c BackupCommand) prepare(ref WorkloadRef) (BackupCommand, error) {
	ns, err := ValidateNamespace(ref.ManagedRoot, ref.Slug, "", ref.WorkloadDir)
	if err != nil {
		return c, err
	}
	id := c.Identity
	if ref.Target.HostKeyFingerprint == "" || id.Server == "" || id.Server != ref.Target.ServerID || id.Slug != ref.Slug ||
		id.ID == "" || (id.Template == "") == (id.TemplateID == "") || c.ReleaseTask == "" || c.Revision <= 0 || c.Version <= 0 ||
		c.RequestID == "" || c.AttemptID == "" || !backupDigest(c.ApprovalDigest) {
		return c, errInvalidBackupFrame
	}
	if c.Action == "begin" {
		r := c.Release
		if r == nil || r.Task != c.ReleaseTask || r.ID != id.ID || r.Version != c.Version || r.Revision != c.Revision ||
			c.Method == nil || !backupDigest(c.EnvSHA) || c.ComposeProject != "" && (id.Type != "docker_compose" || c.ComposeProject != ManagedComposeProjectName(id.Slug)) {
			return c, errInvalidBackupFrame
		}
	} else {
		if c.Release != nil || c.Method != nil || c.EnvSHA != "" || c.ComposeProject != "" || len(c.Env) != 0 {
			return c, errInvalidBackupFrame
		}
		switch c.Action {
		case "manifest", "fetch":
			if !backupDigest(c.ManifestDigest) || c.Action == "fetch" && (c.Index < 0 || c.Size < 0 || !backupDigest(c.SHA)) {
				return c, errInvalidBackupFrame
			}
		case "status", "ack", "discard":
		default:
			return c, errInvalidBackupFrame
		}
	}
	c.Dir, c.Protocol = ns.WorkloadDir, 1
	return c, nil
}

// Validate checks the exact serialized request before persisting dispatch.
// A request that cannot be sent must never leave an unresolved remote claim.
func (c BackupCommand) Validate(ref WorkloadRef) error {
	c, err := c.prepare(ref)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(c)
	if err != nil || len(raw) > 65536 {
		return errInvalidBackupFrame
	}
	return nil
}

func backupHeader(data []byte, res *BackupResult) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return errInvalidBackupFrame
	}
	seen := map[string]bool{}
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || seen[key] || strings.ToLower(key) != key {
			return errInvalidBackupFrame
		}
		seen[key] = true
		var value json.RawMessage
		if dec.Decode(&value) != nil || string(value) == "null" {
			return errInvalidBackupFrame
		}
	}
	if !seen["length"] || !seen["sha256"] || !json.Valid(data) {
		return errInvalidBackupFrame
	}
	dec = json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(res) != nil {
		return errInvalidBackupFrame
	}
	return nil
}

func backupExchange(rw io.ReadWriter, c BackupCommand, output io.Writer) (BackupResult, error) {
	var res BackupResult
	raw, err := json.Marshal(c)
	if err != nil || len(raw) > 65536 {
		return res, errInvalidBackupFrame
	}
	if _, err = io.Copy(rw, bytes.NewReader(append(binary.BigEndian.AppendUint32(nil, uint32(len(raw))), raw...))); err != nil {
		return res, err
	}
	var size uint32
	if err = binary.Read(rw, binary.BigEndian, &size); err != nil || size < 2 || size > 65536 {
		return res, errInvalidBackupFrame
	}
	b := make([]byte, size)
	if _, err = io.ReadFull(rw, b); err != nil || backupHeader(b, &res) != nil || res.Protocol != 1 || res.AttemptID != c.AttemptID || res.Action != c.Action || res.RequestID != c.RequestID || res.Length < 0 {
		return res, errInvalidBackupFrame
	}
	switch c.Action {
	case "manifest", "fetch":
		if res.Status != "sealed" || res.ManifestDigest != c.ManifestDigest {
			return res, errInvalidBackupFrame
		}
		if c.Action == "manifest" && (res.Length > 64<<20 || res.Length == 0 || res.SHA != c.ManifestDigest) || c.Action == "fetch" && (res.Length != c.Size || res.SHA != c.SHA) {
			return res, errInvalidBackupFrame
		}
		hash := sha256.New()
		if _, err = io.CopyN(io.MultiWriter(output, hash), rw, res.Length); err != nil {
			return res, err
		}
		if hex.EncodeToString(hash.Sum(nil)) != res.SHA {
			return res, errInvalidBackupFrame
		}
	case "begin", "status", "ack", "discard":
		if res.Length != 0 || res.SHA != "" || res.Status != "sealed" && res.ManifestDigest != "" {
			return res, errInvalidBackupFrame
		}
		if c.Action == "ack" || c.Action == "discard" {
			if res.Status != "acknowledged" {
				return res, errInvalidBackupFrame
			}
			break
		}
		switch res.Status {
		case "sealed":
			if !backupDigest(res.ManifestDigest) {
				return res, errInvalidBackupFrame
			}
		case "not_started":
			if c.Action != "begin" {
				return res, errInvalidBackupFrame
			}
		case "running", "unknown", "failed":
		default:
			return res, errInvalidBackupFrame
		}
	default:
		return res, errInvalidBackupFrame
	}
	if n, err := rw.Read(make([]byte, 1)); n != 0 || err != io.EOF {
		return res, errInvalidBackupFrame
	}
	return res, nil
}

type progressWriter struct {
	io.Writer
	timer    *time.Timer
	duration time.Duration
}

func (w progressWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	if n > 0 {
		w.timer.Reset(w.duration)
	}
	return n, err
}

// Backup has its own framed file stream. No body, program output, variables
// or untrusted errors are sent to the ordinary task output buffer.
func (d *SystemdDriver) Backup(ctx context.Context, ref WorkloadRef, c BackupCommand, out io.Writer, idle time.Duration) (BackupResult, error) {
	var res BackupResult
	c, err := c.prepare(ref)
	if err != nil {
		return res, err
	}
	transport, ok := d.exec.(remote.DuplexExecutor)
	if !ok {
		return res, errInvalidBackupFrame
	}
	script, _, _ := strings.Cut(projectScript, "if __name__ == '__main__':")
	cmd := sudoPrefix(ref.Target.UseSudo && ref.Target.Username != "root") + "python3 -I -c " + ShellQuote(script+"\n"+backupPython)
	if idle > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		timer := time.AfterFunc(idle, cancel)
		defer timer.Stop()
		out = progressWriter{out, timer, idle}
	}
	err = transport.ExecDuplex(ctx, ref.Target, cmd, func(rw io.ReadWriter) error {
		var e error
		res, e = backupExchange(rw, c, out)
		return e
	})
	if err != nil {
		return BackupResult{}, mapRemoteError(err)
	}
	return res, nil
}
