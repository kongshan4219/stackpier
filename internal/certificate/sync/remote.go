package certsync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path"
	"regexp"
	"strings"

	"github.com/kongshan4219/stackpier/internal/remote"
)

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

const (
	certOwnerFile   = ".stackpier-cert-owner.json"
	certLockFile    = ".stackpier-cert-lock"
	certIntentFile  = ".stackpier-cert-intent.json"
	certHistoryFile = ".stackpier-cert-history.json"
	certCreateLock  = ".stackpier-cert-create.lock"

	maxCertFileBytes = 2 * 1024 * 1024
	maxMetaFileBytes = 262144
	maxOwnerBytes    = 65536
)

var (
	publicFileModes = map[string]int{
		"fullchain.pem": 0o644,
		"cert.pem":      0o644,
		"chain.pem":     0o644,
		"privkey.pem":   0o600,
	}
	publicFileNames = []string{"cert.pem", "chain.pem", "fullchain.pem", "privkey.pem"}

	reSafeSegment = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	reDirName     = regexp.MustCompile(`^[a-z0-9_][a-z0-9._-]{0,254}$`)
	reHexSHA256   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reMountOctal  = regexp.MustCompile(`\\([0-7]{3})`)

	errPermissionDenied = errors.New("remote permission denied")
)

type syncReasonError struct {
	reason string
}

func (e *syncReasonError) Error() string { return e.reason }

func syncErr(reason string) error { return &syncReasonError{reason: reason} }

func asSyncReason(err error) (string, bool) {
	var se *syncReasonError
	if errors.As(err, &se) {
		return se.reason, true
	}
	return "", false
}

type sshRemoteDriver struct {
	exec     remote.Executor
	uploader remote.Uploader
}

func newSSHRemoteDriver(exec remote.Executor) RemoteDriver {
	var up remote.Uploader
	if exec != nil {
		up, _ = exec.(remote.Uploader)
	}
	return &sshRemoteDriver{exec: exec, uploader: up}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func safeSegment(name string) bool {
	return reSafeSegment.MatchString(name) && name != "." && name != ".."
}

func validateTargetPrivilege(target remote.Target) error {
	if target.Username != "root" && !target.UseSudo {
		return errPermissionDenied
	}
	return nil
}

func validateManagedPaths(managedRoot, dirName, directory string) error {
	if !strings.HasPrefix(managedRoot, "/") || strings.ContainsRune(managedRoot, '\x00') {
		return syncErr(ReasonPathConflict)
	}
	for _, seg := range strings.Split(managedRoot, "/") {
		if seg == "." || seg == ".." {
			return syncErr(ReasonPathConflict)
		}
	}
	if !reDirName.MatchString(dirName) || strings.HasSuffix(dirName, ".") {
		return syncErr(ReasonPathConflict)
	}
	if directory != path.Join(managedRoot, "cert", dirName) {
		return syncErr(ReasonPathConflict)
	}
	return nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func createLockName(dirName string) string {
	return certCreateLock + "-" + sha256Hex([]byte(dirName))
}

func (d *sshRemoteDriver) Sync(ctx context.Context, target remote.Target, req RemoteSyncRequest) (RemoteSyncResult, error) {
	var out RemoteSyncResult
	if strings.TrimSpace(target.HostKeyFingerprint) == "" {
		return out, errors.New("unverified host key fingerprint")
	}
	// Never learn or replace host keys during certificate synchronization.
	target.OnHostKeyLearned = nil
	if err := validateTargetPrivilege(target); err != nil {
		return RemoteSyncResult{Status: ResultFailed, Error: ReasonPermissionDenied}, nil
	}
	if d.exec == nil {
		return out, errors.New("remote command transport unavailable")
	}
	if d.uploader == nil {
		return out, errors.New("remote upload transport unavailable")
	}
	if err := validateManagedPaths(req.ManagedRoot, req.DirectoryName, req.Directory); err != nil {
		return RemoteSyncResult{Status: ResultFailed, Error: ReasonPathConflict}, nil
	}
	if !safeSegment(req.OperationID) || !safeSegment(req.DeliveryID) {
		return RemoteSyncResult{Status: ResultFailed, Error: ReasonTransferFailed}, nil
	}

	r := &certRunner{
		exec:     d.exec,
		uploader: d.uploader,
		target:   target,
		needSudo: target.Username != "root",
	}

	var uploadSent bool
	var switched bool
	res, err := r.runSync(ctx, req, &uploadSent, &switched)
	res.UploadSent = uploadSent
	if err != nil {
		if reason, ok := asSyncReason(err); ok {
			status := ResultFailed
			if switched {
				status = ResultNeedsReview
			}
			res.Status = status
			res.Error = reason
			return res, nil
		}
		return res, err
	}
	return res, nil
}

func (d *sshRemoteDriver) Reconcile(ctx context.Context, target remote.Target, req RemoteReconcileRequest) (RemoteReconcileResult, error) {
	var out RemoteReconcileResult
	if strings.TrimSpace(target.HostKeyFingerprint) == "" {
		return out, errors.New("unverified host key fingerprint")
	}
	target.OnHostKeyLearned = nil
	if err := validateTargetPrivilege(target); err != nil {
		return RemoteReconcileResult{Error: ReasonPermissionDenied}, nil
	}
	if d.exec == nil {
		return out, errors.New("remote command transport unavailable")
	}
	if err := validateManagedPaths(req.ManagedRoot, req.DirectoryName, req.Directory); err != nil {
		return RemoteReconcileResult{Error: ReasonPathConflict}, nil
	}

	r := &certRunner{
		exec:     d.exec,
		uploader: d.uploader,
		target:   target,
		needSudo: target.Username != "root",
	}
	res, err := r.runReconcile(ctx, req)
	if err != nil {
		if reason, ok := asSyncReason(err); ok {
			return RemoteReconcileResult{Error: reason}, nil
		}
		return out, err
	}
	return res, nil
}

func (r *certRunner) runReconcile(ctx context.Context, req RemoteReconcileRequest) (RemoteReconcileResult, error) {
	if err := r.checkPrivilege(ctx); err != nil {
		return RemoteReconcileResult{}, err
	}
	snap, err := r.inspectCertState(ctx, req.ManagedRoot, req.DirectoryName, false)
	if err != nil {
		return RemoteReconcileResult{}, err
	}
	if err := validateMountinfo(snap, req.Directory); err != nil {
		return RemoteReconcileResult{}, err
	}
	if snap.certBaseAbsent {
		return RemoteReconcileResult{Status: "not_written"}, nil
	}
	certDev, err := validateAncestorsAndBase(snap, req.ManagedRoot)
	if err != nil {
		return RemoteReconcileResult{}, err
	}
	if snap.createLockBusy {
		return RemoteReconcileResult{}, syncErr("busy")
	}
	if snap.createLockStat != nil {
		if err := checkLockStat(*snap.createLockStat, certDev); err != nil {
			return RemoteReconcileResult{}, err
		}
	}
	if snap.dirAbsent {
		return RemoteReconcileResult{Status: "not_written"}, nil
	}
	if err := checkPrivateDirStat(snap.dirStat, certDev); err != nil {
		return RemoteReconcileResult{}, err
	}
	if snap.dirLockBusy {
		return RemoteReconcileResult{}, syncErr("busy")
	}
	if snap.dirLockStat != nil {
		if err := checkLockStat(*snap.dirLockStat, certDev); err != nil {
			return RemoteReconcileResult{}, err
		}
	}
	ownerDirID, err := validateOwnerRecord(snap, certDev, ownerExpectation{
		ManagerID:         req.ManagerID,
		CertificateID:     req.CertificateID,
		ServerID:          req.ServerID,
		DirectoryName:     req.DirectoryName,
		Directory:         req.Directory,
		DirectoryIdentity: req.DirectoryIdentity,
	})
	if err != nil {
		return RemoteReconcileResult{}, err
	}
	delivery, hashes, err := validatePublicLayout(snap, certDev)
	if err != nil {
		return RemoteReconcileResult{}, err
	}

	status := "unknown"
	if delivery == req.DeliveryID && hashesEqual(hashes, req.ExpectedHashes) {
		proof, err := readProofRecord(snap, certDev, certIntentFile)
		if err != nil {
			return RemoteReconcileResult{}, err
		}
		if proof == nil {
			proof, err = readProofRecord(snap, certDev, certHistoryFile)
			if err != nil {
				return RemoteReconcileResult{}, err
			}
		}
		if proof != nil && proof.OperationID == req.OperationID && proof.DeliveryID == delivery {
			status = "matched_expected"
		}
	} else if delivery == req.PreviousDeliveryID && hashesEqual(hashes, req.PreviousHashes) {
		status = "matched_previous"
	}

	return RemoteReconcileResult{
		Status:            status,
		DeliveryID:        delivery,
		DirectoryIdentity: ownerDirID,
	}, nil
}

func (r *certRunner) runSync(ctx context.Context, req RemoteSyncRequest, uploadSent *bool, switched *bool) (RemoteSyncResult, error) {
	if err := r.checkPrivilege(ctx); err != nil {
		return RemoteSyncResult{}, err
	}
	snap, err := r.inspectCertState(ctx, req.ManagedRoot, req.DirectoryName, true)
	if err != nil {
		return RemoteSyncResult{}, err
	}
	if err := validateMountinfo(snap, req.Directory); err != nil {
		return RemoteSyncResult{}, err
	}
	certDev, err := validateAncestorsAndBase(snap, req.ManagedRoot)
	if err != nil {
		return RemoteSyncResult{}, err
	}
	if snap.createLockBusy {
		return RemoteSyncResult{}, syncErr("busy")
	}
	if snap.createLockStat != nil {
		if err := checkLockStat(*snap.createLockStat, certDev); err != nil {
			return RemoteSyncResult{}, err
		}
	}

	if snap.dirAbsent {
		return r.handleFirstDelivery(ctx, req, snap, certDev, uploadSent, switched)
	}
	return r.handleExistingDelivery(ctx, req, snap, certDev, uploadSent, switched)
}

func (r *certRunner) handleFirstDelivery(ctx context.Context, req RemoteSyncRequest, snap *remoteSnapshot, certDev uint64, uploadSent *bool, switched *bool) (RemoteSyncResult, error) {
	owner := req.NewDirectoryIdentity
	if !safeSegment(owner) || req.DirectoryIdentity != "" {
		return RemoteSyncResult{}, syncErr(ReasonPathConflict)
	}
	stageName := ".stage-" + req.OperationID
	if snap.baseEntries[stageName] {
		return RemoteSyncResult{}, syncErr(ReasonPathConflict)
	}
	if req.PrepareUpload == nil {
		return RemoteSyncResult{}, syncErr(ReasonTransferFailed)
	}
	files, proceed, prepErr := req.PrepareUpload(ctx, true, "", owner)
	if prepErr != nil {
		return RemoteSyncResult{}, prepErr
	}
	if !proceed {
		return RemoteSyncResult{
			Status:            ResultSuperseded,
			FirstDelivery:     true,
			DirectoryIdentity: owner,
		}, nil
	}
	if err := verifyLocalFiles(files, req.ExpectedHashes); err != nil {
		return RemoteSyncResult{FirstDelivery: true, DirectoryIdentity: owner}, err
	}
	*uploadSent = true

	stageDir, err := r.uploadToPrivateStage(ctx, files)
	if err != nil {
		return RemoteSyncResult{FirstDelivery: true, DirectoryIdentity: owner}, err
	}
	defer r.cleanupSFTPStage(context.Background(), stageDir)

	ownerJSON, err := json.Marshal(ownerRecord{
		ManagerID:         req.ManagerID,
		CertificateID:     req.CertificateID,
		ServerID:          req.ServerID,
		DirectoryName:     req.DirectoryName,
		Directory:         req.Directory,
		DirectoryIdentity: owner,
	})
	if err != nil {
		return RemoteSyncResult{FirstDelivery: true, DirectoryIdentity: owner}, err
	}
	historyJSON, err := json.Marshal(proofRecord{
		DeliveryID:  req.DeliveryID,
		OperationID: req.OperationID,
		Deliveries:  []string{req.DeliveryID},
	})
	if err != nil {
		return RemoteSyncResult{FirstDelivery: true, DirectoryIdentity: owner}, err
	}

	if err := r.stageFirstDelivery(ctx, req, stageDir, stageName, certDev, ownerJSON, historyJSON); err != nil {
		_ = r.removeFirstStage(context.Background(), req, stageName, certDev)
		return RemoteSyncResult{FirstDelivery: true, DirectoryIdentity: owner}, err
	}

	if req.AuthorizeSwitch == nil {
		_ = r.removeFirstStage(context.Background(), req, stageName, certDev)
		return RemoteSyncResult{FirstDelivery: true, DirectoryIdentity: owner}, errors.New("missing switch authorizer")
	}
	allow, authErr := req.AuthorizeSwitch(ctx)
	if authErr != nil {
		_ = r.removeFirstStage(context.Background(), req, stageName, certDev)
		return RemoteSyncResult{FirstDelivery: true, DirectoryIdentity: owner}, authErr
	}
	if !allow {
		if err := r.removeFirstStage(ctx, req, stageName, certDev); err != nil {
			return RemoteSyncResult{FirstDelivery: true, DirectoryIdentity: owner}, err
		}
		return RemoteSyncResult{
			Status:            ResultSuperseded,
			FirstDelivery:     true,
			DirectoryIdentity: owner,
		}, nil
	}

	stageIno, err := r.commitFirstDelivery(ctx, req, stageName, certDev)
	if err != nil {
		if !*switched {
			_ = r.removeFirstStage(context.Background(), req, stageName, certDev)
		}
		return RemoteSyncResult{FirstDelivery: true, DirectoryIdentity: owner}, err
	}
	*switched = true

	verifyReq := req
	verifyReq.DirectoryIdentity = owner
	if _, err := r.verifyFreshFromRoot(ctx, verifyReq, certDev, stageIno, req.DeliveryID, req.ExpectedHashes); err != nil {
		return RemoteSyncResult{FirstDelivery: true, DirectoryIdentity: owner}, err
	}

	return RemoteSyncResult{
		Status:            ResultSynced,
		DeliveryID:        req.DeliveryID,
		DirectoryIdentity: owner,
		FirstDelivery:     true,
	}, nil
}

func (r *certRunner) handleExistingDelivery(ctx context.Context, req RemoteSyncRequest, snap *remoteSnapshot, certDev uint64, uploadSent *bool, switched *bool) (RemoteSyncResult, error) {
	if err := checkPrivateDirStat(snap.dirStat, certDev); err != nil {
		return RemoteSyncResult{}, err
	}
	if snap.dirLockBusy {
		return RemoteSyncResult{}, syncErr("busy")
	}
	if snap.dirLockStat != nil {
		if err := checkLockStat(*snap.dirLockStat, certDev); err != nil {
			return RemoteSyncResult{}, err
		}
	}
	owner, err := validateOwnerRecord(snap, certDev, ownerExpectation{
		ManagerID:         req.ManagerID,
		CertificateID:     req.CertificateID,
		ServerID:          req.ServerID,
		DirectoryName:     req.DirectoryName,
		Directory:         req.Directory,
		DirectoryIdentity: req.DirectoryIdentity,
	})
	if err != nil {
		return RemoteSyncResult{}, err
	}
	req.DirectoryIdentity = owner

	previous, hashes, err := validatePublicLayout(snap, certDev)
	if err != nil {
		return RemoteSyncResult{}, err
	}
	if err := checkAllowedDirEntries(snap.dirEntries); err != nil {
		return RemoteSyncResult{}, err
	}

	// Replay interrupted intent cleanup if an intent record was left behind.
	if snap.dirEntries[certIntentFile] {
		oldIntent, err := readIntentRecord(snap, certDev)
		if err != nil {
			return RemoteSyncResult{}, err
		}
		if oldIntent == nil || oldIntent.DirectoryIdentity != owner {
			return RemoteSyncResult{}, syncErr(ReasonPathConflict)
		}
		expectedForCurrent := oldIntent.PreviousHashes
		if previous == oldIntent.DeliveryID {
			expectedForCurrent = oldIntent.ExpectedHashes
		}
		if !hashesEqual(hashes, expectedForCurrent) {
			return RemoteSyncResult{}, syncErr(ReasonPathConflict)
		}
		if err := r.finishIntent(ctx, req, snap, certDev, previous, *oldIntent); err != nil {
			return RemoteSyncResult{}, err
		}
		// Refresh snapshot after finishing previous intent.
		snap, err = r.inspectCertState(ctx, req.ManagedRoot, req.DirectoryName, false)
		if err != nil {
			return RemoteSyncResult{}, err
		}
		if err := validateMountinfo(snap, req.Directory); err != nil {
			return RemoteSyncResult{}, err
		}
		if _, err := validateAncestorsAndBase(snap, req.ManagedRoot); err != nil {
			return RemoteSyncResult{}, err
		}
		if err := checkPrivateDirStat(snap.dirStat, certDev); err != nil {
			return RemoteSyncResult{}, err
		}
	}

	history, err := validateHistoryFor(snap, certDev, previous)
	if err != nil {
		return RemoteSyncResult{}, err
	}
	if !stringSetEqual(snap.versionEntries, history) {
		return RemoteSyncResult{}, syncErr(ReasonPathConflict)
	}
	if hashesEqual(hashes, req.ExpectedHashes) {
		return RemoteSyncResult{
			Status:            ResultUnchanged,
			DeliveryID:        previous,
			DirectoryIdentity: owner,
		}, nil
	}
	for _, g := range history {
		if g == req.DeliveryID {
			return RemoteSyncResult{}, syncErr(ReasonPathConflict)
		}
	}
	if req.PrepareUpload == nil {
		return RemoteSyncResult{}, syncErr(ReasonTransferFailed)
	}
	files, proceed, prepErr := req.PrepareUpload(ctx, false, previous, owner)
	if prepErr != nil {
		return RemoteSyncResult{}, prepErr
	}
	if !proceed {
		return RemoteSyncResult{
			Status:             ResultSuperseded,
			PreviousDeliveryID: previous,
			DirectoryIdentity:  owner,
		}, nil
	}
	if err := verifyLocalFiles(files, req.ExpectedHashes); err != nil {
		return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, err
	}
	*uploadSent = true

	stageDir, err := r.uploadToPrivateStage(ctx, files)
	if err != nil {
		return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, err
	}
	defer r.cleanupSFTPStage(context.Background(), stageDir)

	// Re-verify fresh from root before writing intent and candidate.
	dirIno := snap.dirStat.Ino
	freshSnap, err := r.verifyFreshFromRoot(ctx, req, certDev, dirIno, previous, hashes)
	if err != nil {
		return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, err
	}
	if !stringSetEqual(freshSnap.versionEntries, history) {
		return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, syncErr(ReasonPathConflict)
	}

	intent := intentRecord{
		OperationID:        req.OperationID,
		DeliveryID:         req.DeliveryID,
		PreviousDeliveryID: previous,
		ExpectedHashes:     req.ExpectedHashes,
		PreviousHashes:     hashes,
		DirectoryIdentity:  owner,
	}
	intentJSON, err := json.Marshal(intent)
	if err != nil {
		return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, err
	}

	if err := r.prepareExistingCandidate(ctx, req, stageDir, certDev, intentJSON); err != nil {
		return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, err
	}

	if req.AuthorizeSwitch == nil {
		return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, errors.New("missing switch authorizer")
	}
	allow, authErr := req.AuthorizeSwitch(ctx)
	if authErr != nil {
		return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, authErr
	}
	if !allow {
		cancelSnap, err := r.verifyFreshFromRoot(ctx, req, certDev, dirIno, previous, hashes)
		if err != nil {
			return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, err
		}
		if err := r.finishIntent(ctx, req, cancelSnap, certDev, previous, intent); err != nil {
			return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, err
		}
		return RemoteSyncResult{
			Status:             ResultSuperseded,
			PreviousDeliveryID: previous,
			DirectoryIdentity:  owner,
		}, nil
	}

	// Re-verify before atomic switch.
	if _, err := r.verifyFreshFromRoot(ctx, req, certDev, dirIno, previous, hashes); err != nil {
		return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, err
	}
	if err := r.switchCurrent(ctx, req, req.DeliveryID, req.ExpectedHashes, certDev); err != nil {
		// The remote command may lose its receipt after the atomic switch has
		// already taken effect. Re-read the target before classifying the
		// outcome, so a dropped acknowledgement becomes needs_review rather
		// than a misleading transfer failure.
		if uncertain, inspectErr := r.inspectCertState(ctx, req.ManagedRoot, req.DirectoryName, false); inspectErr == nil &&
			!uncertain.dirAbsent && uncertain.links[".current"].target == ".versions/"+req.DeliveryID {
			*switched = true
			// The switch took effect, so finish the durable intent and trim only
			// generations which are no longer needed. Keep the outcome unknown
			// for the control plane even when this cleanup succeeds.
			if after, verifyErr := r.verifyFreshFromRoot(ctx, req, certDev, dirIno, req.DeliveryID, req.ExpectedHashes); verifyErr == nil {
				_ = r.finishIntent(ctx, req, after, certDev, req.DeliveryID, intent)
			}
			return RemoteSyncResult{DeliveryID: req.DeliveryID, PreviousDeliveryID: previous, DirectoryIdentity: owner}, syncErr(ReasonOutcomeUnknown)
		}
		return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, err
	}
	*switched = true

	afterSnap, readbackErr := r.verifyFreshFromRoot(ctx, req, certDev, dirIno, req.DeliveryID, req.ExpectedHashes)
	if readbackErr != nil {
		// Attempt atomic rollback to previous generation.
		rbSnap, err := r.inspectCertState(ctx, req.ManagedRoot, req.DirectoryName, false)
		if err != nil {
			return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, syncErr(ReasonRollbackFailed)
		}
		if err := validateMountinfo(rbSnap, req.Directory); err != nil {
			return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, syncErr(ReasonRollbackFailed)
		}
		if _, err := validateAncestorsAndBase(rbSnap, req.ManagedRoot); err != nil {
			return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, syncErr(ReasonRollbackFailed)
		}
		if rbSnap.dirAbsent || checkPrivateDirStat(rbSnap.dirStat, certDev) != nil || rbSnap.dirStat.Ino != dirIno {
			return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, syncErr(ReasonRollbackFailed)
		}
		if _, err := validateOwnerRecord(rbSnap, certDev, ownerExpectation{
			ManagerID:         req.ManagerID,
			CertificateID:     req.CertificateID,
			ServerID:          req.ServerID,
			DirectoryName:     req.DirectoryName,
			Directory:         req.Directory,
			DirectoryIdentity: owner,
		}); err != nil {
			return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, syncErr(ReasonRollbackFailed)
		}
		if rbSnap.links[".current"].target != ".versions/"+req.DeliveryID {
			return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, syncErr(ReasonRollbackFailed)
		}
		if err := r.switchCurrent(ctx, req, previous, hashes, certDev); err != nil {
			return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, syncErr(ReasonRollbackFailed)
		}
		rbVerifiedSnap, err := r.verifyFreshFromRoot(ctx, req, certDev, dirIno, previous, hashes)
		if err != nil {
			return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, syncErr(ReasonRollbackFailed)
		}
		if err := r.finishIntent(ctx, req, rbVerifiedSnap, certDev, previous, intent); err != nil {
			return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, syncErr(ReasonRollbackFailed)
		}
		return RemoteSyncResult{
			Status:             ResultRolledBack,
			Reason:             ReasonVerificationFailed,
			DeliveryID:         previous,
			PreviousDeliveryID: previous,
			DirectoryIdentity:  owner,
		}, nil
	}

	if err := r.finishIntent(ctx, req, afterSnap, certDev, req.DeliveryID, intent); err != nil {
		return RemoteSyncResult{PreviousDeliveryID: previous, DirectoryIdentity: owner}, err
	}
	return RemoteSyncResult{
		Status:             ResultSynced,
		DeliveryID:         req.DeliveryID,
		PreviousDeliveryID: previous,
		DirectoryIdentity:  owner,
	}, nil
}

func verifyLocalFiles(files map[string][]byte, expectedHashes map[string]string) error {
	if len(files) != len(publicFileModes) {
		return syncErr(ReasonTransferFailed)
	}
	for _, name := range publicFileNames {
		data, ok := files[name]
		if !ok {
			return syncErr(ReasonTransferFailed)
		}
		if sha256Hex(data) != expectedHashes[name] {
			return syncErr(ReasonVerificationFailed)
		}
	}
	return nil
}

func (r *certRunner) uploadToPrivateStage(ctx context.Context, files map[string][]byte) (string, error) {
	stageDir, err := r.createSFTPStage(ctx)
	if err != nil {
		return "", err
	}
	for _, name := range publicFileNames {
		if err := r.uploader.Upload(ctx, r.target, path.Join(stageDir, name), bytes.NewReader(files[name])); err != nil {
			r.cleanupSFTPStage(context.Background(), stageDir)
			return "", err
		}
	}
	return stageDir, nil
}
