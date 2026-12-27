package certsync_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/apperr"
	"github.com/kongshan4219/stackpier/internal/certificate"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
	certsync "github.com/kongshan4219/stackpier/internal/certificate/sync"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/server"
	"github.com/kongshan4219/stackpier/internal/store"
	"github.com/kongshan4219/stackpier/internal/task"
)

type fakeRemoteState struct {
	mu           sync.Mutex
	dirs         map[string]map[string][]byte // serverID|dir -> files
	dirIDs       map[string]string            // serverID|dir -> dirIdentity
	deliveryIDs  map[string]string            // serverID|dir -> current deliveryID
	uploadCalls  int
	syncCalls    int
	reconcileCnt int
	onSync       func(ctx context.Context, target remote.Target, req certsync.RemoteSyncRequest) (certsync.RemoteSyncResult, error, bool)
	onReconcile  func(ctx context.Context, target remote.Target, req certsync.RemoteReconcileRequest) (certsync.RemoteReconcileResult, error, bool)
}

func newFakeRemote() *fakeRemoteState {
	return &fakeRemoteState{
		dirs:        map[string]map[string][]byte{},
		dirIDs:      map[string]string{},
		deliveryIDs: map[string]string{},
	}
}

func (f *fakeRemoteState) key(serverID, dir string) string { return serverID + "|" + dir }

func hashMap(files map[string][]byte) map[string]string {
	out := make(map[string]string, len(files))
	for k, v := range files {
		sum := sha256.Sum256(v)
		out[k] = hex.EncodeToString(sum[:])
	}
	return out
}

func (f *fakeRemoteState) Sync(ctx context.Context, target remote.Target, req certsync.RemoteSyncRequest) (certsync.RemoteSyncResult, error) {
	f.mu.Lock()
	f.syncCalls++
	hook := f.onSync
	f.mu.Unlock()
	if hook != nil {
		if res, err, handled := hook(ctx, target, req); handled {
			return res, err
		}
	}
	k := f.key(target.ServerID, req.Directory)
	f.mu.Lock()
	existing, exists := f.dirs[k]
	dirID := f.dirIDs[k]
	prevDel := f.deliveryIDs[k]
	f.mu.Unlock()

	if exists {
		if req.DirectoryIdentity != "" && req.DirectoryIdentity != dirID {
			return certsync.RemoteSyncResult{Error: certsync.ReasonPathConflict}, nil
		}
		if equalHashes(hashMap(existing), req.ExpectedHashes) {
			return certsync.RemoteSyncResult{
				Status:            certsync.ResultUnchanged,
				DeliveryID:        prevDel,
				DirectoryIdentity: dirID,
				UploadSent:        false,
			}, nil
		}
	} else {
		dirID = req.NewDirectoryIdentity
	}

	files, proceed, err := req.PrepareUpload(ctx, !exists, prevDel, dirID)
	if err != nil {
		return certsync.RemoteSyncResult{}, err
	}
	if proceed {
		proceed, err = req.AuthorizeSwitch(ctx)
		if err != nil {
			return certsync.RemoteSyncResult{UploadSent: true}, err
		}
	}
	if !proceed {
		return certsync.RemoteSyncResult{Status: certsync.ResultSuperseded, DirectoryIdentity: dirID}, nil
	}
	f.mu.Lock()
	f.uploadCalls++
	cloned := make(map[string][]byte, len(files))
	for name, b := range files {
		cloned[name] = append([]byte(nil), b...)
	}
	f.dirs[k] = cloned
	f.dirIDs[k] = dirID
	f.deliveryIDs[k] = req.DeliveryID
	f.mu.Unlock()
	return certsync.RemoteSyncResult{
		Status:             certsync.ResultSynced,
		DeliveryID:         req.DeliveryID,
		PreviousDeliveryID: prevDel,
		DirectoryIdentity:  dirID,
		FirstDelivery:      !exists,
		UploadSent:         true,
	}, nil
}

func (f *fakeRemoteState) Reconcile(ctx context.Context, target remote.Target, req certsync.RemoteReconcileRequest) (certsync.RemoteReconcileResult, error) {
	f.mu.Lock()
	f.reconcileCnt++
	hook := f.onReconcile
	f.mu.Unlock()
	if hook != nil {
		if res, err, handled := hook(ctx, target, req); handled {
			return res, err
		}
	}
	k := f.key(target.ServerID, req.Directory)
	f.mu.Lock()
	existing, exists := f.dirs[k]
	dirID := f.dirIDs[k]
	curDel := f.deliveryIDs[k]
	f.mu.Unlock()
	if !exists {
		return certsync.RemoteReconcileResult{Status: "not_written"}, nil
	}
	if req.DirectoryIdentity != "" && req.DirectoryIdentity != dirID {
		return certsync.RemoteReconcileResult{Error: certsync.ReasonPathConflict}, nil
	}
	actual := hashMap(existing)
	if len(req.ExpectedHashes) > 0 && equalHashes(actual, req.ExpectedHashes) {
		return certsync.RemoteReconcileResult{Status: "matched_expected", DeliveryID: curDel, DirectoryIdentity: dirID}, nil
	}
	if len(req.PreviousHashes) > 0 && equalHashes(actual, req.PreviousHashes) {
		return certsync.RemoteReconcileResult{Status: "matched_previous", DeliveryID: curDel, DirectoryIdentity: dirID}, nil
	}
	return certsync.RemoteReconcileResult{Status: "unknown", DeliveryID: curDel, DirectoryIdentity: dirID}, nil
}

func equalHashes(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

type testCA struct {
	rootCert  *x509.Certificate
	rootKey   *ecdsa.PrivateKey
	interCert *x509.Certificate
	interKey  *ecdsa.PrivateKey
	roots     *x509.CertPool
	serial    int64
}

func newTestCA(t *testing.T) *testCA {
	t.Helper()
	now := time.Now().Add(-time.Hour)
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rootTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "Test Root CA"},
		NotBefore:             now,
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	rootCert, err := x509.ParseCertificate(rootDER)
	if err != nil {
		t.Fatal(err)
	}
	interKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	interTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(2),
		Subject:               pkix.Name{CommonName: "Test Inter CA"},
		NotBefore:             now,
		NotAfter:              now.Add(5 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	interDER, err := x509.CreateCertificate(rand.Reader, interTmpl, rootCert, &interKey.PublicKey, rootKey)
	if err != nil {
		t.Fatal(err)
	}
	interCert, err := x509.ParseCertificate(interDER)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(rootCert)
	return &testCA{rootCert: rootCert, rootKey: rootKey, interCert: interCert, interKey: interKey, roots: pool, serial: 100}
}

func (ca *testCA) issueLeaf(t *testing.T, domains []string) material.Input {
	t.Helper()
	ca.serial++
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(-time.Minute)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(ca.serial),
		Subject:      pkix.Name{CommonName: domains[0]},
		DNSNames:     domains,
		NotBefore:    now,
		NotAfter:     now.Add(90 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, tmpl, ca.interCert, &leafKey.PublicKey, ca.interKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	interPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.interCert.Raw})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	return material.Input{
		FullchainPEM:  string(leafPEM) + string(interPEM),
		PrivateKeyPEM: string(keyPEM),
	}
}

type harness struct {
	t       *testing.T
	dir     string
	db      *sql.DB
	ca      *testCA
	files   *material.Store
	certs   *certificate.Service
	servers *server.Repository
	srvSvc  *server.Service
	tasks   *task.Service
	remote  *fakeRemoteState
	syncSvc *certsync.Service
	nowMu   sync.Mutex
	curNow  time.Time
	hookMu  sync.Mutex
	hooks   []struct{ dest, body string }
	sendErr string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "stackpier.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	ca := newTestCA(t)
	h := &harness{
		t:      t,
		dir:    dir,
		db:     db,
		ca:     ca,
		curNow: time.Now(),
		remote: newFakeRemote(),
	}
	nowFn := func() time.Time {
		h.nowMu.Lock()
		defer h.nowMu.Unlock()
		return h.curNow
	}
	sendFn := func(_ context.Context, dest, body string) string {
		h.hookMu.Lock()
		defer h.hookMu.Unlock()
		h.hooks = append(h.hooks, struct{ dest, body string }{dest, body})
		return h.sendErr
	}

	h.certs = certificate.New(db, dir, certificate.Options{
		Roots:      ca.roots,
		Now:        nowFn,
		WebhookIDs: []string{"wh-1"},
		Send:       sendFn,
	})
	if err := h.certs.Initialize(); err != nil {
		t.Fatal(err)
	}
	h.files = h.certs.Material()

	h.servers = server.NewRepository(db)
	h.srvSvc = server.NewService(h.servers, nil, 30, 5, nil)

	h.tasks = task.NewService(db, nil, task.WithMaxConcurrency(4), task.WithPollInterval(10*time.Millisecond))
	h.tasks.UseProjectTemplates()

	h.syncSvc = certsync.New(db, h.files, h.servers, h.tasks, nil, certsync.Options{
		Now:        nowFn,
		WebhookIDs: []string{"wh-1"},
		Send:       sendFn,
		RemoteHook: h.remote,
	})
	h.tasks.SetRunner(task.RunnerFunc(func(ctx context.Context, exec *task.Execution) (task.ExecutionResult, error) {
		if exec.Task.Action == task.ActionCertificateSync {
			return h.syncSvc.RunTask(ctx, exec)
		}
		return task.ExecutionResult{}, errors.New("unexpected non-cert-sync task")
	}))
	return h
}

func (h *harness) addServer(name, host, username string, useSudo bool, managedRoot, fp string) server.Server {
	h.t.Helper()
	srv, err := h.srvSvc.Create(h.t.Context(), server.CreateInput{
		Name:        name,
		Host:        host,
		Username:    username,
		AuthType:    remote.AuthTypePassword,
		SSHSecret:   "ssh-secret-value-" + name,
		UseSudo:     &useSudo,
		ManagedRoot: &managedRoot,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	if fp != "" {
		if _, err := h.db.Exec(`UPDATE servers SET host_key_fingerprint=?, status='online' WHERE id=?`, fp, srv.ID); err != nil {
			h.t.Fatal(err)
		}
		srv.HostKeyFingerprint = fp
		srv.Status = server.StatusOnline
	}
	return srv
}

func (h *harness) insertCert(name, dirName string, domains []string) string {
	h.t.Helper()
	certID := uuid.NewString()
	def := certificate.Definition{
		ID:                certID,
		Name:              name,
		Revision:          1,
		DirectoryName:     dirName,
		Source:            "import",
		PrimaryDomain:     domains[0],
		AdditionalDomains: domains[1:],
		KeyAlgorithm:      "ec_p256",
		RenewBeforeDays:   15,
	}
	raw, _ := json.Marshal(def)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := h.db.Exec(`
		INSERT INTO certificates(id,name,directory_name,source,revision,auto_renew,config_json,created_at,updated_at)
		VALUES(?,?,?,'import',1,0,?,?,?)`, certID, name, dirName, string(raw), now, now); err != nil {
		h.t.Fatal(err)
	}
	return certID
}

// publishVersion commits a new certificate version (and local directory +
// certificate_publications + certificate_sync_pending) cleanly on any OS,
// including Windows where renameat2 local exchange isn't available.
func (h *harness) publishVersion(certID, dirName string, domains []string, input material.Input, opID string) string {
	h.t.Helper()
	v, err := h.files.Validate(input, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	vid := uuid.NewString()
	runID := uuid.NewString()
	now := time.Now().UTC().Format(time.RFC3339Nano)

	var counter int
	var curVer sql.NullString
	if err := h.db.QueryRow(`SELECT version_counter, current_version_id FROM certificates WHERE id=?`, certID).Scan(&counter, &curVer); err != nil {
		h.t.Fatal(err)
	}
	counter++
	v.ID = vid
	v.Number = counter
	v.Source = "import"
	v.CreatedAt = time.Now()

	// Build exact 4 files + sealed history matching material.Store layout so ExportForSync verifies cleanly.
	fmap := extractFourFiles(h.t, h.ca, input)
	hashes := hashMap(fmap)
	sealedKey, err := h.files.Seal("version", certID+"/"+vid, fmap["privkey.pem"])
	if err != nil {
		h.t.Fatal(err)
	}
	manifestBytes, _ := json.Marshal(v)
	histFiles := map[string][]byte{
		"fullchain.pem": fmap["fullchain.pem"],
		"key.enc":       sealedKey,
		"manifest.json": manifestBytes,
	}
	histHashes := hashMap(histFiles)
	histDir := filepath.Join(h.dir, "cert", ".history", certID, vid)
	pubDir := filepath.Join(h.dir, "cert", dirName)
	histID := writeDirFiles(h.t, histDir, histFiles)
	pubID := writeDirFiles(h.t, pubDir, fmap)

	type fp struct {
		ID     string
		Hashes map[string]string
	}
	rec := struct {
		material.Version
		History, Public fp
	}{
		Version: v,
		History: fp{ID: histID, Hashes: histHashes},
		Public:  fp{ID: pubID, Hashes: hashes},
	}
	recJSON, _ := json.Marshal(rec)

	tx, err := h.db.BeginTx(h.t.Context(), nil)
	if err != nil {
		h.t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO certificate_runs(id,action,trigger,status,stage,certificate_id,after_version_id,data_json,created_at,updated_at) VALUES(?,'import','manual','succeeded','publish',?,?,'{}',?,?)`, runID, certID, vid, now, now); err != nil {
		h.t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO certificate_versions(id,certificate_id,number,source,run_id,data_json,digest,identity,created_at) VALUES(?,?,?,'import',?,?,?,?,?)`, vid, certID, counter, runID, string(recJSON), v.Digest, histID, now); err != nil {
		h.t.Fatal(err)
	}
	if _, err := tx.Exec(`UPDATE certificates SET current_version_id=?, version_counter=?, directory_identity=?, updated_at=? WHERE id=?`, vid, counter, pubID, now, certID); err != nil {
		h.t.Fatal(err)
	}
	if opID == "" {
		opID = uuid.NewString()
	}
	if err := recordPublicationForTestTx(tx, certID, vid, opID, now); err != nil {
		h.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		h.t.Fatal(err)
	}
	h.syncSvc.Wake()
	return vid
}

func (h *harness) restoreVersion(certID, dirName, vid string, input material.Input, opID string) {
	h.t.Helper()
	fmap := extractFourFiles(h.t, h.ca, input)
	pubDir := filepath.Join(h.dir, "cert", dirName)
	pubID := writeDirFiles(h.t, pubDir, fmap)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := h.db.BeginTx(h.t.Context(), nil)
	if err != nil {
		h.t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE certificates SET current_version_id=?, directory_identity=?, auto_renew=0, revision=revision+1, updated_at=? WHERE id=?`, vid, pubID, now, certID); err != nil {
		h.t.Fatal(err)
	}
	if opID == "" {
		opID = uuid.NewString()
	}
	if err := recordPublicationForTestTx(tx, certID, vid, opID, now); err != nil {
		h.t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		h.t.Fatal(err)
	}
	h.syncSvc.Wake()
}

func recordPublicationForTestTx(tx *sql.Tx, certID, vid, opID, now string) error {
	pubID := uuid.NewString()
	res, err := tx.Exec(`
		INSERT INTO certificate_publications(id, certificate_id, version_id, operation_id, created_at)
		VALUES(?, ?, ?, ?, ?) ON CONFLICT(operation_id) DO NOTHING`, pubID, certID, vid, opID, now)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	var seq int64
	if err := tx.QueryRow(`SELECT seq, id FROM certificate_publications WHERE operation_id=?`, opID).Scan(&seq, &pubID); err != nil {
		return err
	}
	_, err = tx.Exec(`
		INSERT INTO certificate_sync_pending(target_id, certificate_id, publication_id, publication_seq, version_id, target_revision, created_at, updated_at)
		SELECT id, certificate_id, ?, ?, ?, revision, ?, ?
		FROM certificate_sync_targets
		WHERE certificate_id=? AND auto_sync=1 AND frozen=0 AND needs_review=0
		ON CONFLICT(target_id) DO UPDATE SET
			publication_id=excluded.publication_id,
			publication_seq=excluded.publication_seq,
			version_id=excluded.version_id,
			target_revision=excluded.target_revision,
			updated_at=excluded.updated_at
		WHERE excluded.publication_seq > certificate_sync_pending.publication_seq`,
		pubID, seq, vid, now, now, certID)
	return err
}

func extractFourFiles(t *testing.T, ca *testCA, in material.Input) map[string][]byte {
	t.Helper()
	b1, rest := pem.Decode([]byte(in.FullchainPEM))
	b2, _ := pem.Decode(rest)
	leaf := pem.EncodeToMemory(b1)
	chain := pem.EncodeToMemory(b2)
	full := append(append([]byte(nil), leaf...), chain...)
	return map[string][]byte{
		"cert.pem":      leaf,
		"chain.pem":     chain,
		"fullchain.pem": full,
		"privkey.pem":   []byte(in.PrivateKeyPEM),
	}
}

func (h *harness) waitTask(id string) task.Task {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tsk, err := h.tasks.Get(h.t.Context(), id)
		if err != nil {
			h.t.Fatal(err)
		}
		if tsk.Status == task.StatusSucceeded || tsk.Status == task.StatusFailed {
			return tsk
		}
		time.Sleep(15 * time.Millisecond)
	}
	h.t.Fatalf("timed out waiting for task %s", id)
	return task.Task{}
}

func (h *harness) startWorkers() func() {
	h.t.Helper()
	if err := h.tasks.Start(h.t.Context()); err != nil {
		h.t.Fatal(err)
	}
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = h.tasks.Stop(ctx)
	}
}

func boolPtr(b bool) *bool { return &b }

func TestAT37RelationshipsPreviewIdempotencyAndValidation(t *testing.T) {
	h := newHarness(t)
	srvA := h.addServer("srv-a", "10.0.0.1", "root", false, "/opt/stackpier", "SHA256:aaa")
	srvB := h.addServer("srv-b", "10.0.0.2", "root", false, "/opt/custom-root", "SHA256:bbb")
	srvUntrusted := h.addServer("srv-untrusted", "10.0.0.3", "root", false, "/opt/stackpier", "")

	cert1 := h.insertCert("Wildcard", "example.com", []string{"example.com", "*.example.com"})
	cert2 := h.insertCert("Second", "second.example.com", []string{"second.example.com"})

	// Unpublished certificate blocks sync_now=true, allows sync_now=false.
	pBlocked, err := h.syncSvc.PreviewAdd(t.Context(), cert1, certsync.AddInput{
		Revision:  1,
		ServerIDs: []string{srvA.ID, srvB.ID},
		AutoSync:  boolPtr(true),
		SyncNow:   boolPtr(true),
	})
	if err != nil {
		t.Fatal(err)
	}
	if pBlocked.ConfirmToken != "" || len(pBlocked.Blockers) == 0 || pBlocked.Blockers[0] != "no_current_version" {
		t.Fatalf("expected no_current_version blocker, got %+v", pBlocked)
	}

	// Untrusted host key blocks entire batch without partial writes.
	pUntrusted, err := h.syncSvc.PreviewAdd(t.Context(), cert1, certsync.AddInput{
		Revision:  1,
		ServerIDs: []string{srvA.ID, srvUntrusted.ID},
		AutoSync:  boolPtr(true),
		SyncNow:   boolPtr(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if pUntrusted.ConfirmToken != "" || len(pUntrusted.Blockers) == 0 || pUntrusted.Blockers[0] != "identity_changed" {
		t.Fatalf("expected identity_changed blocker, got %+v", pUntrusted)
	}

	// Duplicate server_ids rejected with 400.
	if _, err := h.syncSvc.PreviewAdd(t.Context(), cert1, certsync.AddInput{
		Revision:  1,
		ServerIDs: []string{srvA.ID, srvA.ID},
		AutoSync:  boolPtr(true),
		SyncNow:   boolPtr(false),
	}); err == nil {
		t.Fatal("duplicate server_ids accepted")
	}

	// Preview + Add with sync_now=false on unpublished cert succeeds; verify custom managed_root path.
	pOK, err := h.syncSvc.PreviewAdd(t.Context(), cert1, certsync.AddInput{
		Revision:  1,
		ServerIDs: []string{srvA.ID, srvB.ID},
		AutoSync:  boolPtr(true),
		SyncNow:   boolPtr(false),
	})
	if err != nil || pOK.ConfirmToken == "" {
		t.Fatalf("preview failed: %+v %v", pOK, err)
	}
	if pOK.Scope.Targets[0].Directory != "/opt/stackpier/cert/example.com" || pOK.Scope.Targets[1].Directory != "/opt/custom-root/cert/example.com" {
		t.Fatalf("unexpected directories: %+v", pOK.Scope.Targets)
	}

	// Expired preview rejected.
	h.nowMu.Lock()
	h.curNow = h.curNow.Add(15 * time.Minute)
	h.nowMu.Unlock()
	if _, err := h.syncSvc.Add(t.Context(), uuid.NewString(), cert1, certsync.AddInput{
		Revision:     1,
		ServerIDs:    []string{srvA.ID, srvB.ID},
		AutoSync:     boolPtr(true),
		SyncNow:      boolPtr(false),
		ConfirmToken: pOK.ConfirmToken,
	}); err == nil {
		t.Fatal("expired preview accepted")
	}
	h.nowMu.Lock()
	h.curNow = h.curNow.Add(-15 * time.Minute)
	h.nowMu.Unlock()

	// Idempotent Add + Request receipt lookup.
	reqKey := uuid.NewString()
	missingRec, err := h.syncSvc.Request(t.Context(), reqKey)
	if err != nil || missingRec.Status != 0 || len(missingRec.Data) != 0 {
		t.Fatalf("expected empty request receipt, got %+v %v", missingRec, err)
	}

	addIn := certsync.AddInput{
		Revision:     1,
		ServerIDs:    []string{srvA.ID, srvB.ID},
		AutoSync:     boolPtr(true),
		SyncNow:      boolPtr(false),
		ConfirmToken: pOK.ConfirmToken,
	}
	rep1, err := h.syncSvc.Add(t.Context(), reqKey, cert1, addIn)
	if err != nil || rep1.Status != 201 {
		t.Fatalf("add failed: %+v %v", rep1, err)
	}
	// Replay same Idempotency-Key returns identical receipt without duplicating rows.
	rep2, err := h.syncSvc.Add(t.Context(), reqKey, cert1, addIn)
	if err != nil || rep2.Status != 201 || string(rep1.Data) != string(rep2.Data) {
		t.Fatalf("idempotent replay mismatch: %s vs %s (%v)", rep1.Data, rep2.Data, err)
	}
	foundRec, err := h.syncSvc.Request(t.Context(), reqKey)
	if err != nil || foundRec.Status != 201 || string(foundRec.Data) != string(rep1.Data) {
		t.Fatalf("request lookup mismatch: %+v %v", foundRec, err)
	}

	// Verify waiting state & server A can also receive cert2.
	targets, err := h.syncSvc.ListByCertificate(t.Context(), cert1)
	if err != nil || len(targets) != 2 || targets[0].State != certsync.StateWaiting || targets[1].State != certsync.StateWaiting {
		t.Fatalf("unexpected targets: %+v %v", targets, err)
	}

	p2, err := h.syncSvc.PreviewAdd(t.Context(), cert2, certsync.AddInput{
		Revision:  1,
		ServerIDs: []string{srvA.ID},
		AutoSync:  boolPtr(false),
		SyncNow:   boolPtr(false),
	})
	if err != nil || p2.ConfirmToken == "" {
		t.Fatalf("preview cert2 failed: %+v %v", p2, err)
	}
	if _, err := h.syncSvc.Add(t.Context(), uuid.NewString(), cert2, certsync.AddInput{
		Revision:     1,
		ServerIDs:    []string{srvA.ID},
		AutoSync:     boolPtr(false),
		SyncNow:      boolPtr(false),
		ConfirmToken: p2.ConfirmToken,
	}); err != nil {
		t.Fatal(err)
	}
	byA, err := h.syncSvc.ListByServer(t.Context(), srvA.ID)
	if err != nil || len(byA) != 2 {
		t.Fatalf("expected 2 certs on server A, got %+v %v", byA, err)
	}
}

func TestAT38AT39PublishPartialFailureRetryZeroUploadAndWebhook(t *testing.T) {
	h := newHarness(t)
	stop := h.startWorkers()
	defer stop()

	// Configure webhook destination in certificate_settings.
	if _, err := h.db.Exec(`UPDATE certificate_settings SET webhook_ids='["wh-1"]' WHERE id=1`); err != nil {
		t.Fatal(err)
	}

	srvA := h.addServer("srv-a", "10.0.0.1", "root", false, "/opt/stackpier", "SHA256:aaa")
	srvB := h.addServer("srv-b", "10.0.0.2", "root", false, "/opt/stackpier", "SHA256:bbb")
	srvC := h.addServer("srv-c", "10.0.0.3", "root", false, "/opt/stackpier", "SHA256:ccc")

	domains := []string{"example.com", "*.example.com"}
	certID := h.insertCert("Wildcard", "example.com", domains)
	v1In := h.ca.issueLeaf(t, domains)
	v1 := h.publishVersion(certID, "example.com", domains, v1In, "op-v1")

	// Add A & B with auto_sync=true, sync_now=true; add C with auto_sync=false, sync_now=false.
	pAB, err := h.syncSvc.PreviewAdd(t.Context(), certID, certsync.AddInput{
		Revision: 1, ServerIDs: []string{srvA.ID, srvB.ID}, AutoSync: boolPtr(true), SyncNow: boolPtr(true),
	})
	if err != nil || pAB.ConfirmToken == "" {
		t.Fatalf("preview AB: %+v %v", pAB, err)
	}
	repAB, err := h.syncSvc.Add(t.Context(), uuid.NewString(), certID, certsync.AddInput{
		Revision: 1, ServerIDs: []string{srvA.ID, srvB.ID}, AutoSync: boolPtr(true), SyncNow: boolPtr(true), ConfirmToken: pAB.ConfirmToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	var addedAB certsync.AddResult
	_ = json.Unmarshal(repAB.Data, &addedAB)
	for _, it := range addedAB.Items {
		tsk := h.waitTask(it.TaskID)
		if tsk.Status != task.StatusSucceeded || tsk.CertificateSync == nil || tsk.CertificateSync.Result != certsync.ResultSynced {
			t.Fatalf("initial sync failed: %+v", tsk)
		}
	}

	pC, err := h.syncSvc.PreviewAdd(t.Context(), certID, certsync.AddInput{
		Revision: 1, ServerIDs: []string{srvC.ID}, AutoSync: boolPtr(false), SyncNow: boolPtr(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	repC, err := h.syncSvc.Add(t.Context(), uuid.NewString(), certID, certsync.AddInput{
		Revision: 1, ServerIDs: []string{srvC.ID}, AutoSync: boolPtr(false), SyncNow: boolPtr(false), ConfirmToken: pC.ConfirmToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	var addedC certsync.AddResult
	_ = json.Unmarshal(repC.Data, &addedC)
	targetA := addedAB.Targets[0].ID
	targetB := addedAB.Targets[1].ID
	targetC := addedC.Targets[0].ID

	// Make B offline, publish V2 -> A succeeds, B fails (preserving V1 verified_version_id!), C not triggered.
	h.remote.mu.Lock()
	h.remote.onSync = func(_ context.Context, target remote.Target, _ certsync.RemoteSyncRequest) (certsync.RemoteSyncResult, error, bool) {
		if target.ServerID == srvB.ID {
			return certsync.RemoteSyncResult{}, &remote.ConnectError{Message: "connection refused"}, true
		}
		return certsync.RemoteSyncResult{}, nil, false
	}
	h.remote.mu.Unlock()

	v2In := h.ca.issueLeaf(t, domains)
	v2 := h.publishVersion(certID, "example.com", domains, v2In, "op-v2")
	// Duplicate operation_id completion receipt must NOT record a second publication or duplicate sync.
	txDup, err := h.db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := recordPublicationForTestTx(txDup, certID, v2, "op-v2", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := txDup.Commit(); err != nil {
		t.Fatal(err)
	}

	n, err := h.syncSvc.DispatchPending(t.Context())
	if err != nil || n != 2 {
		t.Fatalf("expected 2 dispatched tasks (A and B only), got %d (%v)", n, err)
	}
	// Wait for both tasks.
	targets, _ := h.syncSvc.ListByCertificate(t.Context(), certID)
	var failedBTaskID string
	for _, tg := range targets {
		if tg.LastTaskID != nil {
			h.waitTask(*tg.LastTaskID)
		}
	}
	targets, _ = h.syncSvc.ListByCertificate(t.Context(), certID)
	for _, tg := range targets {
		switch tg.ID {
		case targetA:
			if tg.State != certsync.StateSynced || tg.VerifiedVersionID == nil || *tg.VerifiedVersionID != v2 {
				t.Fatalf("expected A synced to v2, got %+v", tg)
			}
		case targetB:
			if tg.State != certsync.StateFailed || tg.VerifiedVersionID == nil || *tg.VerifiedVersionID != v1 || tg.Reason == nil || *tg.Reason != certsync.ReasonServerOffline {
				t.Fatalf("expected B failed preserving v1, got %+v", tg)
			}
			failedBTaskID = *tg.LastTaskID
		case targetC:
			if tg.LastTaskID != nil {
				t.Fatalf("disabled target C should not have auto-synced: %+v", tg)
			}
		}
	}

	// Webhook notification for B failure: fail first delivery, retry delivers without triggering sync!
	h.hookMu.Lock()
	h.sendErr = "temporary_500"
	h.hookMu.Unlock()
	if err := h.syncSvc.DeliverNotification(t.Context()); err != nil {
		t.Fatalf("deliver notify try 1: %v", err)
	}
	syncCallsBefore := h.remote.syncCalls
	h.nowMu.Lock()
	h.curNow = h.curNow.Add(2 * time.Minute)
	h.nowMu.Unlock()
	h.hookMu.Lock()
	h.sendErr = ""
	h.hookMu.Unlock()
	if err := h.syncSvc.DeliverNotification(t.Context()); err != nil {
		t.Fatalf("deliver notify try 2: %v", err)
	}
	if h.remote.syncCalls != syncCallsBefore {
		t.Fatal("webhook retry triggered certificate sync")
	}
	bTask, _ := h.tasks.Get(t.Context(), failedBTaskID)
	if bTask.CertificateSync.NotificationState != "sent" {
		t.Fatalf("expected notification_state=sent, got %+v", bTask.CertificateSync)
	}
	// Verify webhook body contains no private key material.
	h.hookMu.Lock()
	for _, hk := range h.hooks {
		if strings.Contains(hk.body, "PRIVATE KEY") || strings.Contains(hk.body, "ssh-secret") {
			t.Fatalf("secret leaked into webhook body: %s", hk.body)
		}
	}
	h.hookMu.Unlock()

	// Bring B back online and retry B individually with retry_of.
	h.remote.mu.Lock()
	h.remote.onSync = nil
	h.remote.mu.Unlock()
	retryRep, err := h.syncSvc.SyncTarget(t.Context(), uuid.NewString(), certID, targetB, certsync.SyncInput{
		Revision: 1, VersionID: v2, RetryOf: failedBTaskID,
	})
	if err != nil || retryRep.Status != 202 {
		t.Fatalf("retry B failed: %+v %v", retryRep, err)
	}
	var retryReceipt certsync.TaskReceipt
	_ = json.Unmarshal(retryRep.Data, &retryReceipt)
	retryTask := h.waitTask(retryReceipt.TaskID)
	if retryTask.Status != task.StatusSucceeded || retryTask.CertificateSync.Trigger != certsync.TriggerRetry || *retryTask.CertificateSync.RetryOf != failedBTaskID {
		t.Fatalf("unexpected retry task: %+v", retryTask)
	}

	// Same-version re-sync on A must verify unchanged with ZERO upload!
	uploadsBefore := h.remote.uploadCalls
	reSyncRep, err := h.syncSvc.SyncTarget(t.Context(), uuid.NewString(), certID, targetA, certsync.SyncInput{
		Revision: 1, VersionID: v2,
	})
	if err != nil {
		t.Fatal(err)
	}
	var reSyncReceipt certsync.TaskReceipt
	_ = json.Unmarshal(reSyncRep.Data, &reSyncReceipt)
	reSyncTask := h.waitTask(reSyncReceipt.TaskID)
	if reSyncTask.Status != task.StatusSucceeded || reSyncTask.CertificateSync.Result != certsync.ResultUnchanged {
		t.Fatalf("expected unchanged, got %+v", reSyncTask)
	}
	if h.remote.uploadCalls != uploadsBefore {
		t.Fatalf("expected zero upload for unchanged sync, uploads %d -> %d", uploadsBefore, h.remote.uploadCalls)
	}

	// Disabled target C can still be manually synced individually!
	cRep, err := h.syncSvc.SyncTarget(t.Context(), uuid.NewString(), certID, targetC, certsync.SyncInput{
		Revision: 1, VersionID: v2,
	})
	if err != nil {
		t.Fatal(err)
	}
	var cReceipt certsync.TaskReceipt
	_ = json.Unmarshal(cRep.Data, &cReceipt)
	if h.waitTask(cReceipt.TaskID).Status != task.StatusSucceeded {
		t.Fatal("manual sync on disabled target failed")
	}

	// Restore older version V1 -> triggers automatic sync even though V1 number < V2 number!
	h.restoreVersion(certID, "example.com", v1, v1In, "op-restore-v1")
	n, err = h.syncSvc.DispatchPending(t.Context())
	if err != nil || n != 2 {
		t.Fatalf("expected 2 auto-sync tasks on restore to v1, got %d (%v)", n, err)
	}
	targets, _ = h.syncSvc.ListByCertificate(t.Context(), certID)
	for _, tg := range targets {
		if tg.ID == targetA || tg.ID == targetB {
			h.waitTask(*tg.LastTaskID)
		}
	}
	targets, _ = h.syncSvc.ListByCertificate(t.Context(), certID)
	for _, tg := range targets {
		if (tg.ID == targetA || tg.ID == targetB) && (tg.State != certsync.StateSynced || *tg.VerifiedVersionID != v1) {
			t.Fatalf("expected restored v1 synced on %s, got %+v", tg.ID, tg)
		}
	}
}

func TestAR15OrderingSupersedeAndRestartRecovery(t *testing.T) {
	h := newHarness(t)
	srvA := h.addServer("srv-a", "10.0.0.1", "root", false, "/opt/stackpier", "SHA256:aaa")
	domains := []string{"order.example.com"}
	certID := h.insertCert("Order", "order.example.com", domains)
	v1In := h.ca.issueLeaf(t, domains)
	v1 := h.publishVersion(certID, "order.example.com", domains, v1In, "op-1")

	p, _ := h.syncSvc.PreviewAdd(t.Context(), certID, certsync.AddInput{
		Revision: 1, ServerIDs: []string{srvA.ID}, AutoSync: boolPtr(true), SyncNow: boolPtr(false),
	})
	rep, err := h.syncSvc.Add(t.Context(), uuid.NewString(), certID, certsync.AddInput{
		Revision: 1, ServerIDs: []string{srvA.ID}, AutoSync: boolPtr(true), SyncNow: boolPtr(false), ConfirmToken: p.ConfirmToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	var added certsync.AddResult
	_ = json.Unmarshal(rep.Data, &added)
	targetID := added.Targets[0].ID

	// Publish V2 then V3 before DispatchPending (simulating restart right after local commit before enqueue):
	// Pending coalesces to latest publication V3!
	v2In := h.ca.issueLeaf(t, domains)
	_ = h.publishVersion(certID, "order.example.com", domains, v2In, "op-2")
	v3In := h.ca.issueLeaf(t, domains)
	v3 := h.publishVersion(certID, "order.example.com", domains, v3In, "op-3")

	n, err := h.syncSvc.DispatchPending(t.Context())
	if err != nil || n != 1 {
		t.Fatalf("expected 1 coalesced task, got %d (%v)", n, err)
	}
	var enqueuedVer string
	var taskID string
	if err := h.db.QueryRow(`SELECT task_id, version_id FROM certificate_sync_tasks WHERE target_id=? AND active=1`, targetID).Scan(&taskID, &enqueuedVer); err != nil {
		t.Fatal(err)
	}
	if enqueuedVer != v3 {
		t.Fatalf("expected coalesced v3=%s, got %s", v3, enqueuedVer)
	}

	// Simulate crash before write_started (worker claimed or pending) -> RecoverInterrupted preserves publish intent!
	if _, err := h.tasks.RecoverInterrupted(t.Context()); err != nil {
		t.Fatal(err)
	}
	var pendingVer string
	if err := h.db.QueryRow(`SELECT version_id FROM certificate_sync_pending WHERE target_id=?`, targetID).Scan(&pendingVer); err != nil || pendingVer != v3 {
		t.Fatalf("expected publish intent v3 preserved in pending, got %q (%v)", pendingVer, err)
	}

	// Turning off auto_sync cancels pending automatic intent!
	if _, err := h.syncSvc.Patch(t.Context(), uuid.NewString(), certID, targetID, certsync.PatchInput{
		Revision: 1, AutoSync: boolPtr(false),
	}); err != nil {
		t.Fatal(err)
	}
	var pendingCnt int
	_ = h.db.QueryRow(`SELECT count(*) FROM certificate_sync_pending WHERE target_id=?`, targetID).Scan(&pendingCnt)
	if pendingCnt != 0 {
		t.Fatalf("disabling auto_sync did not clear pending row")
	}

	// Re-enable auto_sync (requires preview!), then test slow transfer superseded by restore to V1!
	pp, err := h.syncSvc.PreviewPatch(t.Context(), certID, targetID, certsync.PatchInput{Revision: 2, AutoSync: boolPtr(true)})
	if err != nil || pp.ConfirmToken == "" {
		t.Fatalf("preview patch enable failed: %+v %v", pp, err)
	}
	if _, err := h.syncSvc.Patch(t.Context(), uuid.NewString(), certID, targetID, certsync.PatchInput{
		Revision: 2, AutoSync: boolPtr(true), ConfirmToken: pp.ConfirmToken,
	}); err != nil {
		t.Fatal(err)
	}

	stop := h.startWorkers()
	defer stop()

	// Start manual sync of V3, and inside BeforeTransfer restore V1 so V3 task sees it's superseded!
	var restoredOnce sync.Once
	h.syncSvc.BeforeTransfer = func(_ context.Context, _ string, _ string) error {
		restoredOnce.Do(func() {
			h.restoreVersion(certID, "order.example.com", v1, v1In, "op-restore-v1-during-transfer")
		})
		return nil
	}
	sRep, err := h.syncSvc.SyncTarget(t.Context(), uuid.NewString(), certID, targetID, certsync.SyncInput{
		Revision: 3, VersionID: v3,
	})
	if err != nil {
		t.Fatal(err)
	}
	var rec certsync.TaskReceipt
	_ = json.Unmarshal(sRep.Data, &rec)
	tOld := h.waitTask(rec.TaskID)
	if tOld.CertificateSync.Result != certsync.ResultSuperseded {
		t.Fatalf("expected superseded result, got %+v", tOld.CertificateSync)
	}
	h.syncSvc.BeforeTransfer = nil

	// Dispatch pending restored V1 -> succeeds and verifies V1!
	n, err = h.syncSvc.DispatchPending(t.Context())
	if err != nil || n != 1 {
		t.Fatalf("expected 1 dispatched restore task, got %d (%v)", n, err)
	}
	targets, _ := h.syncSvc.ListByCertificate(t.Context(), certID)
	tNew := h.waitTask(*targets[0].LastTaskID)
	if tNew.Status != task.StatusSucceeded || *tNew.CertificateSync.VerifiedVersionID != v1 {
		t.Fatalf("expected restored v1 synced, got %+v", tNew)
	}
}

func TestAR16RemoteDisconnectRollbackAndReconcile(t *testing.T) {
	h := newHarness(t)
	stop := h.startWorkers()
	defer stop()

	srvA := h.addServer("srv-a", "10.0.0.1", "root", false, "/opt/stackpier", "SHA256:aaa")
	domains := []string{"rec.example.com"}
	certID := h.insertCert("Rec", "rec.example.com", domains)
	v1In := h.ca.issueLeaf(t, domains)
	v1 := h.publishVersion(certID, "rec.example.com", domains, v1In, "op-1")

	p, _ := h.syncSvc.PreviewAdd(t.Context(), certID, certsync.AddInput{
		Revision: 1, ServerIDs: []string{srvA.ID}, AutoSync: boolPtr(true), SyncNow: boolPtr(false),
	})
	rep, _ := h.syncSvc.Add(t.Context(), uuid.NewString(), certID, certsync.AddInput{
		Revision: 1, ServerIDs: []string{srvA.ID}, AutoSync: boolPtr(true), SyncNow: boolPtr(false), ConfirmToken: p.ConfirmToken,
	})
	var added certsync.AddResult
	_ = json.Unmarshal(rep.Data, &added)
	targetID := added.Targets[0].ID

	// Case 1: First delivery disconnects AFTER upload (remote actually did NOT publish) -> needs_review (never rolled_back!).
	h.remote.mu.Lock()
	h.remote.onSync = func(ctx context.Context, _ remote.Target, req certsync.RemoteSyncRequest) (certsync.RemoteSyncResult, error, bool) {
		_, _, _ = req.PrepareUpload(ctx, true, "", req.NewDirectoryIdentity)
		return certsync.RemoteSyncResult{UploadSent: true, FirstDelivery: true}, &remote.ConnectError{Message: "connection reset"}, true
	}
	h.remote.mu.Unlock()

	sRep, _ := h.syncSvc.SyncTarget(t.Context(), uuid.NewString(), certID, targetID, certsync.SyncInput{Revision: 1, VersionID: v1})
	var sRec certsync.TaskReceipt
	_ = json.Unmarshal(sRep.Data, &sRec)
	t1 := h.waitTask(sRec.TaskID)
	if t1.CertificateSync.Result != certsync.ResultNeedsReview {
		t.Fatalf("expected needs_review on first delivery disconnect, got %+v", t1.CertificateSync)
	}
	// Sync blocked while needs_review!
	if _, err := h.syncSvc.SyncTarget(t.Context(), uuid.NewString(), certID, targetID, certsync.SyncInput{Revision: 1, VersionID: v1}); err == nil {
		t.Fatal("sync admitted while target needs_review")
	}

	// Read-only reconcile sees not_written -> clears needs_review as failed, allowing retry!
	h.remote.mu.Lock()
	h.remote.onSync = nil
	h.remote.mu.Unlock()
	rRep, err := h.syncSvc.Reconcile(t.Context(), uuid.NewString(), certID, targetID, certsync.ReconcileInput{Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	var rRec certsync.TaskReceipt
	_ = json.Unmarshal(rRep.Data, &rRec)
	tr1 := h.waitTask(rRec.TaskID)
	if tr1.CertificateSync.Result != certsync.ResultFailed {
		t.Fatalf("expected reconcile failed (not_written), got %+v", tr1.CertificateSync)
	}

	// Retry V1 succeeds cleanly!
	sRep2, err := h.syncSvc.SyncTarget(t.Context(), uuid.NewString(), certID, targetID, certsync.SyncInput{Revision: 1, VersionID: v1})
	if err != nil {
		t.Fatal(err)
	}
	var sRec2 certsync.TaskReceipt
	_ = json.Unmarshal(sRep2.Data, &sRec2)
	if h.waitTask(sRec2.TaskID).Status != task.StatusSucceeded {
		t.Fatal("retry v1 failed")
	}

	// Case 2: Update to V2 switches on remote, then disconnects BEFORE receipt -> needs_review -> reconcile confirms V2 -> synced!
	v2In := h.ca.issueLeaf(t, domains)
	v2 := h.publishVersion(certID, "rec.example.com", domains, v2In, "op-2")
	h.remote.mu.Lock()
	h.remote.onSync = func(ctx context.Context, target remote.Target, req certsync.RemoteSyncRequest) (certsync.RemoteSyncResult, error, bool) {
		k := h.remote.key(target.ServerID, req.Directory)
		h.remote.mu.Lock()
		prevDel := h.remote.deliveryIDs[k]
		dirID := h.remote.dirIDs[k]
		h.remote.mu.Unlock()
		files, _, _ := req.PrepareUpload(ctx, false, prevDel, dirID)
		h.remote.mu.Lock()
		h.remote.dirs[k] = files
		h.remote.deliveryIDs[k] = req.DeliveryID
		h.remote.mu.Unlock()
		return certsync.RemoteSyncResult{UploadSent: true, DirectoryIdentity: dirID}, &remote.TimeoutError{Message: "read timeout"}, true
	}
	h.remote.mu.Unlock()

	_, _ = h.syncSvc.DispatchPending(t.Context())
	targets, _ := h.syncSvc.ListByCertificate(t.Context(), certID)
	t2 := h.waitTask(*targets[0].LastTaskID)
	if t2.CertificateSync.Result != certsync.ResultNeedsReview {
		t.Fatalf("expected needs_review on post-switch timeout, got %+v", t2.CertificateSync)
	}

	h.remote.mu.Lock()
	h.remote.onSync = nil
	h.remote.mu.Unlock()
	rRep2, err := h.syncSvc.Reconcile(t.Context(), uuid.NewString(), certID, targetID, certsync.ReconcileInput{Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	var rRec2 certsync.TaskReceipt
	_ = json.Unmarshal(rRep2.Data, &rRec2)
	tr2 := h.waitTask(rRec2.TaskID)
	if tr2.Status != task.StatusSucceeded || tr2.CertificateSync.Result != certsync.ResultSynced || *tr2.CertificateSync.VerifiedVersionID != v2 {
		t.Fatalf("expected reconcile to confirm switched v2, got %+v", tr2)
	}
}

func TestAR17AndSEC12ProtectionRestoreFreezeAndConfidentiality(t *testing.T) {
	h := newHarness(t)
	srvA := h.addServer("srv-a", "10.0.0.1", "root", false, "/opt/stackpier", "SHA256:aaa")
	domains := []string{"prot.example.com"}
	certID := h.insertCert("Prot", "prot.example.com", domains)
	v1In := h.ca.issueLeaf(t, domains)
	_ = h.publishVersion(certID, "prot.example.com", domains, v1In, "op-1")

	p, _ := h.syncSvc.PreviewAdd(t.Context(), certID, certsync.AddInput{
		Revision: 1, ServerIDs: []string{srvA.ID}, AutoSync: boolPtr(false), SyncNow: boolPtr(false),
	})
	rep, err := h.syncSvc.Add(t.Context(), uuid.NewString(), certID, certsync.AddInput{
		Revision: 1, ServerIDs: []string{srvA.ID}, AutoSync: boolPtr(false), SyncNow: boolPtr(false), ConfirmToken: p.ConfirmToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	var added certsync.AddResult
	_ = json.Unmarshal(rep.Data, &added)
	targetID := added.Targets[0].ID

	// Even with auto_sync=false:
	// 1. Server identity changes (host, port, username, use_sudo, managed_root) blocked with 409 sync_targets_exist!
	newHost := "10.0.0.99"
	newPort := 2222
	newUser := "other"
	newSudo := true
	newRoot := "/opt/other"
	for name, patch := range map[string]server.PatchInput{
		"host":         {Host: &newHost},
		"port":         {Port: &newPort},
		"username":     {Username: &newUser},
		"use_sudo":     {UseSudo: &newSudo},
		"managed_root": {ManagedRoot: &newRoot},
	} {
		_, err := h.srvSvc.Patch(t.Context(), srvA.ID, patch)
		var ae *apperr.AppError
		want := 409
		if name == "username" || name == "use_sudo" {
			want = 400
		}
		if !errors.As(err, &ae) || ae.Status != want {
			t.Fatalf("server patch %s should be blocked with %d, got %v", name, want, err)
		}
	}
	// Rotating ssh_secret on the SAME identity is allowed!
	newSecret := "rotated-ssh-secret"
	if _, err := h.srvSvc.Patch(t.Context(), srvA.ID, server.PatchInput{SSHSecret: &newSecret}); err != nil {
		t.Fatalf("rotating ssh_secret should be allowed: %v", err)
	}
	// TrustHostKey blocked with 409 sync_targets_exist!
	if err := h.servers.TrustHostKeyFingerprint(t.Context(), srvA.ID, srvA.Host, srvA.Port, "SHA256:new", time.Now().Format(time.RFC3339)); err == nil {
		t.Fatal("TrustHostKeyFingerprint succeeded with active sync target")
	}
	// Server delete blocked!
	if err := h.srvSvc.Delete(t.Context(), srvA.ID); err == nil {
		t.Fatal("server delete succeeded with active sync target")
	}
	// Certificate delete preview includes sync_targets_exist blocker!
	delPrev, err := h.certs.Preview(t.Context(), "delete", certID, certificate.Input{Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	if delPrev.ConfirmToken != "" || !contains(delPrev.Blockers, "sync_targets_exist") {
		t.Fatalf("expected cert delete blocker sync_targets_exist, got %+v", delPrev)
	}

	// PauseRestored freezes targets and clears pending!
	if err := certificate.PauseRestored(t.Context(), h.db, h.dir); err != nil {
		t.Fatal(err)
	}
	targets, _ := h.syncSvc.ListByCertificate(t.Context(), certID)
	if len(targets) != 1 || targets[0].State != certsync.StateNeedsReview || targets[0].Reason == nil || *targets[0].Reason != certsync.ReasonAuthorizationFrozen {
		t.Fatalf("expected frozen target after restore, got %+v", targets)
	}
	// Frozen target cannot be reconciled!
	if _, err := h.syncSvc.Reconcile(t.Context(), uuid.NewString(), certID, targetID, certsync.ReconcileInput{Revision: targets[0].Revision}); err == nil {
		t.Fatal("reconcile allowed on frozen target")
	}
	// Frozen target cannot be deleted without acknowledge_unknown=true!
	if _, err := h.syncSvc.Delete(t.Context(), uuid.NewString(), certID, targetID, targets[0].Revision, false); err == nil {
		t.Fatal("delete allowed on frozen target without acknowledge_unknown")
	}
	// Deleting with acknowledge_unknown=true succeeds!
	if _, err := h.syncSvc.Delete(t.Context(), uuid.NewString(), certID, targetID, targets[0].Revision, true); err != nil {
		t.Fatalf("delete with acknowledge_unknown=true failed: %v", err)
	}

	// SEC-13: Verify zero private keys or SSH secrets persisted in any sync table or task output.
	for _, query := range []string{
		`SELECT coalesce(group_concat(target_identity_json || data_json || reason),'') FROM certificate_sync_targets`,
		`SELECT coalesce(group_concat(evidence_json || reason),'') FROM certificate_sync_tasks`,
		`SELECT coalesce(group_concat(data_json),'') FROM certificate_sync_requests`,
		`SELECT coalesce(group_concat(data_json),'') FROM certificate_sync_notifications`,
		`SELECT coalesce(group_concat(payload_json || output || error_message),'') FROM tasks WHERE action='certificate_sync'`,
	} {
		var blob string
		if err := h.db.QueryRow(query).Scan(&blob); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(blob, "PRIVATE KEY") || strings.Contains(blob, "rotated-ssh-secret") || strings.Contains(blob, "ssh-secret-value") {
			t.Fatalf("secret leaked in %s: %s", query, blob)
		}
	}
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

// Queue a publication without starting workers so claim/disable/restart order is deterministic.
func queuedPublication(t *testing.T) (*harness, string, string, string, string, material.Input) {
	h := newHarness(t)
	srv := h.addServer("srv-a", "10.0.0.1", "root", false, "/opt/stackpier", "SHA256:aaa")
	domains := []string{"queue.example.com"}
	cert := h.insertCert("Queue", domains[0], domains)
	first := h.ca.issueLeaf(t, domains)
	v1 := h.publishVersion(cert, domains[0], domains, first, "first")
	in := certsync.AddInput{Revision: 1, ServerIDs: []string{srv.ID}, AutoSync: boolPtr(true), SyncNow: boolPtr(false)}
	preview, err := h.syncSvc.PreviewAdd(t.Context(), cert, in)
	if err != nil {
		t.Fatal(err)
	}
	in.ConfirmToken = preview.ConfirmToken
	rep, err := h.syncSvc.Add(t.Context(), uuid.NewString(), cert, in)
	if err != nil {
		t.Fatal(err)
	}
	var added certsync.AddResult
	if err = json.Unmarshal(rep.Data, &added); err != nil {
		t.Fatal(err)
	}
	target := added.Targets[0].ID
	h.publishVersion(cert, domains[0], domains, h.ca.issueLeaf(t, domains), "second")
	if n, err := h.syncSvc.DispatchPending(t.Context()); n != 1 || err != nil {
		t.Fatalf("dispatch=%d err=%v", n, err)
	}
	var id string
	if err = h.db.QueryRow("SELECT task_id FROM certificate_sync_tasks WHERE target_id=? AND active=1", target).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return h, cert, target, id, v1, first
}

func TestAR15DisableQueuedPublication(t *testing.T) {
	h, cert, target, id, _, _ := queuedPublication(t)
	if _, err := h.syncSvc.Patch(t.Context(), uuid.NewString(), cert, target, certsync.PatchInput{Revision: 1, AutoSync: boolPtr(false)}); err != nil {
		t.Fatal(err)
	}
	defer h.startWorkers()()
	got := h.waitTask(id)
	if got.CertificateSync.Result != certsync.ResultSuperseded || h.remote.uploadCalls != 0 {
		t.Fatalf("disabled queued result=%s uploads=%d", got.CertificateSync.Result, h.remote.uploadCalls)
	}
}

func TestAR15ResumeInterruptedPublicationOnce(t *testing.T) {
	h, _, _, id, _, _ := queuedPublication(t)
	for _, status := range []string{"pending", "running"} {
		if _, err := h.db.Exec("UPDATE tasks SET status=? WHERE id=?", status, id); err != nil {
			t.Fatal(err)
		}
		if _, err := h.tasks.RecoverInterrupted(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n, err := h.syncSvc.DispatchPending(t.Context()); err != nil || n != 1 {
			t.Fatalf("lost %s publication on dispatch: n=%d err=%v", status, n, err)
		}
	}
	defer h.startWorkers()()
	got := h.waitTask(id)
	if got.Status != task.StatusSucceeded || h.remote.uploadCalls != 1 {
		t.Fatalf("restored result=%s uploads=%d", got.Status, h.remote.uploadCalls)
	}
}

func TestAR15RestoreAtSwitch(t *testing.T) {
	h, cert, _, id, v1, in := queuedPublication(t)
	h.syncSvc.BeforeSwitch = func(context.Context, string, string) error {
		h.restoreVersion(cert, "queue.example.com", v1, in, "restore")
		h.syncSvc.BeforeSwitch = nil
		return nil
	}
	defer h.startWorkers()()
	if got := h.waitTask(id); got.CertificateSync.Result != certsync.ResultSuperseded {
		t.Fatalf("stale result=%s", got.CertificateSync.Result)
	}
	if len(h.remote.dirs) != 0 {
		t.Fatal("stale version installed")
	}
	if n, err := h.syncSvc.DispatchPending(t.Context()); err != nil || n != 1 {
		t.Fatalf("lost latest pending: n=%d err=%v", n, err)
	}
}

func TestAR16AmbiguousUploadErrorBlocksRetry(t *testing.T) {
	h, cert, target, id, _, _ := queuedPublication(t)
	h.remote.onSync = func(ctx context.Context, _ remote.Target, req certsync.RemoteSyncRequest) (certsync.RemoteSyncResult, error, bool) {
		_, _, err := req.PrepareUpload(ctx, true, "", req.NewDirectoryIdentity)
		return certsync.RemoteSyncResult{Error: "transfer_failed", UploadSent: true}, err, true
	}
	defer h.startWorkers()()
	got := h.waitTask(id)
	if got.CertificateSync.Result != certsync.ResultNeedsReview {
		t.Fatalf("ambiguous result=%s", got.CertificateSync.Result)
	}
	targets, err := h.syncSvc.ListByCertificate(t.Context(), cert)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.syncSvc.SyncTarget(t.Context(), uuid.NewString(), cert, target, certsync.SyncInput{Revision: 1, VersionID: *targets[0].CurrentVersionID}); err == nil {
		t.Fatal("unsafe retry admitted")
	}
}
