package certsync

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/kongshan4219/stackpier/internal/remote"
)

//go:embed remote_sync.py
var remoteSyncScript string

type RemoteSyncRequest struct {
	ManagerID            string
	CertificateID        string
	ServerID             string
	ManagedRoot          string
	DirectoryName        string
	Directory            string
	DirectoryIdentity    string
	NewDirectoryIdentity string
	OperationID          string
	DeliveryID           string
	ExpectedHashes       map[string]string
	AuthorizeSwitch      func(context.Context) (bool, error)
	PrepareUpload        func(ctx context.Context, firstDelivery bool, previousDeliveryID, dirIdentity string) (map[string][]byte, bool, error)
}

type RemoteSyncResult struct {
	Status             string `json:"status"`
	Error              string `json:"error"`
	Reason             string `json:"reason"`
	DeliveryID         string `json:"delivery_id"`
	PreviousDeliveryID string `json:"previous_delivery_id"`
	DirectoryIdentity  string `json:"directory_identity"`
	FirstDelivery      bool   `json:"first_delivery"`
	UploadSent         bool   `json:"-"`
}

type RemoteReconcileRequest struct {
	OperationID, DeliveryID, PreviousDeliveryID string
	ManagerID                                   string
	CertificateID                               string
	ServerID                                    string
	ManagedRoot                                 string
	DirectoryName                               string
	Directory                                   string
	DirectoryIdentity                           string
	ExpectedHashes                              map[string]string
	PreviousHashes                              map[string]string
}

type RemoteReconcileResult struct {
	Status            string `json:"status"`
	Error             string `json:"error"`
	DeliveryID        string `json:"delivery_id"`
	DirectoryIdentity string `json:"directory_identity"`
}

type sshRemoteDriver struct {
	exec remote.Executor
}

func newSSHRemoteDriver(exec remote.Executor) RemoteDriver {
	return &sshRemoteDriver{exec: exec}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func buildRemoteCommand(target remote.Target) (string, error) {
	if target.Username != "root" && !target.UseSudo {
		return "", errPermissionDenied
	}
	pyCmd := "python3 -I -c " + shellQuote(remoteSyncScript)
	if target.Username != "root" {
		return `sudo -n true >/dev/null 2>&1 || { printf '{"error":"permission_denied"}\n'; exit 0; }; exec sudo -n -- ` + pyCmd, nil
	}
	return pyCmd, nil
}

var (
	errPermissionDenied = errors.New("remote permission denied")
	errSuperseded       = errors.New("sync superseded before upload")
)

func (d *sshRemoteDriver) Sync(ctx context.Context, target remote.Target, req RemoteSyncRequest) (RemoteSyncResult, error) {
	var out RemoteSyncResult
	if strings.TrimSpace(target.HostKeyFingerprint) == "" {
		return out, errors.New("unverified host key fingerprint")
	}
	// Never learn or replace host keys during certificate synchronization.
	target.OnHostKeyLearned = nil
	transport, ok := d.exec.(remote.DuplexExecutor)
	if !ok {
		return out, errors.New("remote duplex transport unavailable")
	}
	cmd, err := buildRemoteCommand(target)
	if err != nil {
		return RemoteSyncResult{Error: ReasonPermissionDenied}, nil
	}

	step1 := map[string]any{
		"op":                     "sync",
		"manager_id":             req.ManagerID,
		"certificate_id":         req.CertificateID,
		"server_id":              req.ServerID,
		"managed_root":           req.ManagedRoot,
		"directory_name":         req.DirectoryName,
		"directory":              req.Directory,
		"directory_identity":     req.DirectoryIdentity,
		"new_directory_identity": req.NewDirectoryIdentity,
		"operation_id":           req.OperationID,
		"delivery_id":            req.DeliveryID,
		"expected_hashes":        req.ExpectedHashes,
	}

	var uploadSent bool
	var superseded bool
	err = transport.ExecDuplex(ctx, target, cmd, func(rw io.ReadWriter) error {
		reader := bufio.NewReader(rw)
		if err := writeJSONLine(rw, step1); err != nil {
			return err
		}
		var reply1 RemoteSyncResult
		if err := readJSONLine(reader, &reply1); err != nil {
			return err
		}
		if reply1.Error != "" || reply1.Status == ResultUnchanged || reply1.Status == ResultSynced || reply1.Status == ResultNeedsReview {
			out = reply1
			return nil
		}
		if reply1.Status != "need_upload" {
			out = RemoteSyncResult{Error: ReasonTransferFailed}
			return nil
		}
		if req.PrepareUpload == nil {
			out = RemoteSyncResult{Error: ReasonTransferFailed}
			return nil
		}
		files, proceed, prepErr := req.PrepareUpload(ctx, reply1.FirstDelivery, reply1.PreviousDeliveryID, reply1.DirectoryIdentity)
		if prepErr != nil {
			return prepErr
		}
		if !proceed {
			superseded = true
			out = RemoteSyncResult{
				Status:             ResultSuperseded,
				DirectoryIdentity:  reply1.DirectoryIdentity,
				PreviousDeliveryID: reply1.PreviousDeliveryID,
			}
			return nil
		}
		encodedFiles := make(map[string]string, len(files))
		for name, data := range files {
			encodedFiles[name] = base64.StdEncoding.EncodeToString(data)
		}
		uploadSent = true
		if err := writeJSONLine(rw, map[string]any{
			"operation_id": req.OperationID,
			"delivery_id":  req.DeliveryID,
			"files":        encodedFiles,
		}); err != nil {
			return err
		}
		var reply2 RemoteSyncResult
		if err := readJSONLine(reader, &reply2); err != nil {
			return err
		}
		if reply2.Status == "ready" {
			if req.AuthorizeSwitch == nil || reply2.DeliveryID != req.DeliveryID || reply2.DirectoryIdentity != reply1.DirectoryIdentity {
				return errors.New("unexpected switch candidate")
			}
			allow, e := req.AuthorizeSwitch(ctx)
			if e != nil {
				return e
			}
			if err := writeJSONLine(rw, map[string]any{"operation_id": req.OperationID, "delivery_id": req.DeliveryID, "commit": allow}); err != nil {
				return err
			}
			reply2 = RemoteSyncResult{}
			if err := readJSONLine(reader, &reply2); err != nil {
				return err
			}
			if !allow && reply2.Status != ResultSuperseded {
				return errors.New("switch cancellation unconfirmed")
			}
		} else if reply2.Error == "" {
			return errors.New("missing switch request")
		}
		reply2.UploadSent = true
		reply2.FirstDelivery = reply1.FirstDelivery
		reply2.PreviousDeliveryID = reply1.PreviousDeliveryID
		if reply2.DirectoryIdentity == "" {
			reply2.DirectoryIdentity = reply1.DirectoryIdentity
		}
		out = reply2
		return nil
	})
	out.UploadSent = uploadSent
	if superseded {
		return out, nil
	}
	if err != nil {
		return out, err
	}
	return out, nil
}

func (d *sshRemoteDriver) Reconcile(ctx context.Context, target remote.Target, req RemoteReconcileRequest) (RemoteReconcileResult, error) {
	var out RemoteReconcileResult
	if strings.TrimSpace(target.HostKeyFingerprint) == "" {
		return out, errors.New("unverified host key fingerprint")
	}
	target.OnHostKeyLearned = nil
	transport, ok := d.exec.(remote.DuplexExecutor)
	if !ok {
		return out, errors.New("remote duplex transport unavailable")
	}
	cmd, err := buildRemoteCommand(target)
	if err != nil {
		return RemoteReconcileResult{Error: ReasonPermissionDenied}, nil
	}
	step := map[string]any{
		"op":           "reconcile",
		"operation_id": req.OperationID, "delivery_id": req.DeliveryID, "previous_delivery_id": req.PreviousDeliveryID,
		"manager_id":         req.ManagerID,
		"certificate_id":     req.CertificateID,
		"server_id":          req.ServerID,
		"managed_root":       req.ManagedRoot,
		"directory_name":     req.DirectoryName,
		"directory":          req.Directory,
		"directory_identity": req.DirectoryIdentity,
		"expected_hashes":    req.ExpectedHashes,
		"previous_hashes":    req.PreviousHashes,
	}
	err = transport.ExecDuplex(ctx, target, cmd, func(rw io.ReadWriter) error {
		reader := bufio.NewReader(rw)
		if err := writeJSONLine(rw, step); err != nil {
			return err
		}
		return readJSONLine(reader, &out)
	})
	if err != nil {
		return out, err
	}
	return out, nil
}

func writeJSONLine(w io.Writer, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	_, err = w.Write(raw)
	return err
}

func readJSONLine(r *bufio.Reader, dst any) error {
	line, err := r.ReadBytes('\n')
	if err != nil && len(line) == 0 {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(string(line)))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}
