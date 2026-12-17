package main

import (
	"bytes"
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
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/certificate"
	"github.com/kongshan4219/stackpier/internal/certificate/material"
	certsync "github.com/kongshan4219/stackpier/internal/certificate/sync"
	"github.com/kongshan4219/stackpier/internal/remote"
	"github.com/kongshan4219/stackpier/internal/store"
)

type wf06Remote struct {
	mu          sync.Mutex
	offline     map[string]bool
	dirs        map[string]map[string][]byte
	dirIDs      map[string]string
	deliveryIDs map[string]string
}

func newWF06Remote() *wf06Remote {
	return &wf06Remote{
		offline:     map[string]bool{},
		dirs:        map[string]map[string][]byte{},
		dirIDs:      map[string]string{},
		deliveryIDs: map[string]string{},
	}
}

func (r *wf06Remote) Sync(ctx context.Context, target remote.Target, req certsync.RemoteSyncRequest) (certsync.RemoteSyncResult, error) {
	r.mu.Lock()
	off := r.offline[target.ServerID]
	k := target.ServerID + "|" + req.Directory
	existing, exists := r.dirs[k]
	dirID := r.dirIDs[k]
	prevDel := r.deliveryIDs[k]
	r.mu.Unlock()
	if off {
		return certsync.RemoteSyncResult{}, &remote.ConnectError{Message: "host unreachable"}
	}
	if exists {
		hashes := map[string]string{}
		for name, b := range existing {
			s := sha256.Sum256(b)
			hashes[name] = hex.EncodeToString(s[:])
		}
		same := len(hashes) == len(req.ExpectedHashes)
		for name, h := range hashes {
			if req.ExpectedHashes[name] != h {
				same = false
			}
		}
		if same {
			return certsync.RemoteSyncResult{Status: certsync.ResultUnchanged, DeliveryID: prevDel, DirectoryIdentity: dirID}, nil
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
	r.mu.Lock()
	r.dirs[k] = files
	r.dirIDs[k] = dirID
	r.deliveryIDs[k] = req.DeliveryID
	r.mu.Unlock()
	return certsync.RemoteSyncResult{
		Status:             certsync.ResultSynced,
		DeliveryID:         req.DeliveryID,
		PreviousDeliveryID: prevDel,
		DirectoryIdentity:  dirID,
		FirstDelivery:      !exists,
		UploadSent:         true,
	}, nil
}

func (r *wf06Remote) Reconcile(context.Context, remote.Target, certsync.RemoteReconcileRequest) (certsync.RemoteReconcileResult, error) {
	return certsync.RemoteReconcileResult{Status: "not_written"}, nil
}

func TestWF06WildcardCertificateSyncTwoServers(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"listen_addr":"127.0.0.1:0","master_key":"wf06-master-key"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// Build isolated synthetic CA.
	now := time.Now().Add(-time.Hour)
	rootKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rootTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "WF06 Root CA"},
		NotBefore: now, NotAfter: now.Add(365 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	rootDER, _ := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &rootKey.PublicKey, rootKey)
	rootCert, _ := x509.ParseCertificate(rootDER)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)

	var serial int64 = 10
	// Build proper 3-tier synthetic CA (root -> intermediate -> leaf) matching material.Validate.
	interKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	interTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "WF06 Inter CA"},
		NotBefore: now, NotAfter: now.Add(365 * 24 * time.Hour),
		KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true,
	}
	interDER, _ := x509.CreateCertificate(rand.Reader, interTmpl, rootCert, &interKey.PublicKey, rootKey)
	interCert, _ := x509.ParseCertificate(interDER)
	interPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: interDER})

	makeCertFiles := func() (material.Input, map[string][]byte) {
		serial++
		lk, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: "example.com"},
			DNSNames:     []string{"example.com", "*.example.com"},
			NotBefore:    now,
			NotAfter:     now.Add(90 * 24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		leafDER, _ := x509.CreateCertificate(rand.Reader, tmpl, interCert, &lk.PublicKey, interKey)
		keyDER, _ := x509.MarshalPKCS8PrivateKey(lk)
		leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
		keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
		full := append(append([]byte(nil), leafPEM...), interPEM...)
		return material.Input{FullchainPEM: string(full), PrivateKeyPEM: string(keyPEM)}, map[string][]byte{
			"cert.pem":      leafPEM,
			"chain.pem":     interPEM,
			"fullchain.pem": full,
			"privkey.pem":   keyPEM,
		}
	}

	fakeRem := newWF06Remote()
	ctx, cancel := context.WithCancel(t.Context())
	addr, exit := startRunForTest(t, ctx, runOptions{
		configPath:         cfgPath,
		certificateOptions: certificate.Options{Roots: roots},
		certSyncOptions:    certsync.Options{RemoteHook: fakeRem},
	}, slog.New(slog.DiscardHandler))
	defer func() {
		cancel()
		if err := waitRunExit(t, exit); err != nil {
			t.Errorf("server exit: %v", err)
		}
	}()

	client := &http.Client{Timeout: 5 * time.Second}
	base := "http://" + addr + "/api/v1"
	call := func(method, path string, body any, idem string) (int, []byte) {
		t.Helper()
		var r io.Reader
		if body != nil {
			raw, _ := json.Marshal(body)
			r = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, base+path, r)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer wf06-master-key")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	// 1. Register servers A and B (zero workloads!).
	createServer := func(name, host, rootDir string) string {
		st, b := call("POST", "/servers", map[string]any{
			"name": name, "host": host, "username": "root",
			"auth_type": "password", "ssh_secret": "pw-" + name, "managed_root": rootDir,
		}, "")
		if st != 201 {
			t.Fatalf("create server %s: %d %s", name, st, b)
		}
		var env struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		_ = json.Unmarshal(b, &env)
		return env.Data.ID
	}
	srvA := createServer("Edge-A", "10.0.1.1", "/opt/stackpier")
	srvB := createServer("Edge-B", "10.0.1.2", "/opt/edge-b")

	// Open SQLite connection to pin host key fingerprints and commit synthetic versions.
	dbPath := filepath.Join(dir, "data", "stackpier.db")
	db, err := store.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, _ = db.Exec(`UPDATE servers SET host_key_fingerprint='SHA256:edgeA', status='online' WHERE id=?`, srvA)
	_, _ = db.Exec(`UPDATE servers SET host_key_fingerprint='SHA256:edgeB', status='online' WHERE id=?`, srvB)

	mStore := material.New(db, filepath.Join(dir, "data"))
	mStore.Roots = roots
	if err := mStore.Initialize(); err != nil {
		t.Fatal(err)
	}
	certID := uuid.NewString()
	defJSON, _ := json.Marshal(certificate.Definition{
		ID: certID, Name: "Wildcard", Revision: 1, DirectoryName: "example.com",
		Source: "import", PrimaryDomain: "example.com", AdditionalDomains: []string{"*.example.com"},
		KeyAlgorithm: "ec_p256", RenewBeforeDays: 15,
	})
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := db.Exec(`INSERT INTO certificates(id,name,directory_name,source,revision,auto_renew,config_json,created_at,updated_at) VALUES(?,'Wildcard','example.com','import',1,0,?,?,?)`, certID, string(defJSON), nowStr, nowStr); err != nil {
		t.Fatal(err)
	}

	publishWF06 := func(opID string) string {
		in, files := makeCertFiles()
		v, err := mStore.Validate(in, nil)
		if err != nil {
			t.Fatal(err)
		}
		vid := uuid.NewString()
		runID := uuid.NewString()
		var counter int
		_ = db.QueryRow(`SELECT version_counter FROM certificates WHERE id=?`, certID).Scan(&counter)
		counter++
		v.ID, v.Number, v.Source, v.CreatedAt = vid, counter, "import", time.Now()
		sealed, err := mStore.Seal("version", certID+"/"+vid, files["privkey.pem"])
		if err != nil {
			t.Fatal(err)
		}
		manBytes, _ := json.Marshal(v)
		histFiles := map[string][]byte{"fullchain.pem": files["fullchain.pem"], "key.enc": sealed, "manifest.json": manBytes}
		histID := writeWF06Dir(t, filepath.Join(dir, "data", "cert", ".history", certID, vid), histFiles)
		pubID := writeWF06Dir(t, filepath.Join(dir, "data", "cert", "example.com"), files)
		hashOf := func(m map[string][]byte) map[string]string {
			out := map[string]string{}
			for k, b := range m {
				s := sha256.Sum256(b)
				out[k] = hex.EncodeToString(s[:])
			}
			return out
		}
		type fp struct {
			ID     string
			Hashes map[string]string
		}
		recJSON, _ := json.Marshal(struct {
			material.Version
			History, Public fp
		}{v, fp{histID, hashOf(histFiles)}, fp{pubID, hashOf(files)}})
		ts := time.Now().UTC().Format(time.RFC3339Nano)
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		_, err = tx.Exec(`INSERT INTO certificate_runs(id,action,trigger,status,stage,certificate_id,after_version_id,data_json,created_at,updated_at) VALUES(?,'import','manual','succeeded','publish',?,?,'{}',?,?)`, runID, certID, vid, ts, ts)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(`INSERT INTO certificate_versions(id,certificate_id,number,source,run_id,data_json,digest,identity,created_at) VALUES(?,?,?,'import',?,?,?,?,?)`, vid, certID, counter, runID, string(recJSON), v.Digest, histID, ts)
		if err != nil {
			t.Fatal(err)
		}
		_, err = tx.Exec(`UPDATE certificates SET current_version_id=?, version_counter=?, directory_identity=?, updated_at=? WHERE id=?`, vid, counter, pubID, ts, certID)
		if err != nil {
			t.Fatal(err)
		}
		pubRowID := uuid.NewString()
		_, err = tx.Exec(`INSERT INTO certificate_publications(id,certificate_id,version_id,operation_id,created_at) VALUES(?,?,?,?,?)`, pubRowID, certID, vid, opID, ts)
		if err != nil {
			t.Fatal(err)
		}
		var seq int64
		_ = tx.QueryRow(`SELECT seq FROM certificate_publications WHERE id=?`, pubRowID).Scan(&seq)
		_, err = tx.Exec(`
			INSERT INTO certificate_sync_pending(target_id,certificate_id,publication_id,publication_seq,version_id,target_revision,created_at,updated_at)
			SELECT id,certificate_id,?,?,?,revision,?,? FROM certificate_sync_targets
			WHERE certificate_id=? AND auto_sync=1 AND frozen=0 AND needs_review=0
			ON CONFLICT(target_id) DO UPDATE SET
				publication_id=excluded.publication_id,
				publication_seq=excluded.publication_seq,
				version_id=excluded.version_id,
				target_revision=excluded.target_revision,
				updated_at=excluded.updated_at
			WHERE excluded.publication_seq > certificate_sync_pending.publication_seq`,
			pubRowID, seq, vid, ts, ts, certID)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return vid
	}

	v2 := publishWF06("wf06-v2")

	// Preview & add A, B with auto_sync=true, sync_now=true.
	st, b := call("POST", "/certificates/"+certID+"/sync-targets/preview", map[string]any{
		"revision": 1, "server_ids": []string{srvA, srvB}, "auto_sync": true, "sync_now": true,
	}, "")
	if st != 200 {
		t.Fatalf("preview add: %d %s", st, b)
	}
	var prevEnv struct {
		Data certsync.Preview `json:"data"`
	}
	_ = json.Unmarshal(b, &prevEnv)

	st, b = call("POST", "/certificates/"+certID+"/sync-targets", map[string]any{
		"revision": 1, "server_ids": []string{srvA, srvB}, "auto_sync": true, "sync_now": true, "confirm_token": prevEnv.Data.ConfirmToken,
	}, uuid.NewString())
	if st != 201 {
		t.Fatalf("add targets: %d %s", st, b)
	}
	var addEnv struct {
		Data certsync.AddResult `json:"data"`
	}
	_ = json.Unmarshal(b, &addEnv)

	waitTargets := func(check func([]certsync.Target) bool) []certsync.Target {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) {
			st, b := call("GET", "/certificates/"+certID+"/sync-targets", nil, "")
			if st == 200 {
				var env struct {
					Data []certsync.Target `json:"data"`
				}
				_ = json.Unmarshal(b, &env)
				if check(env.Data) {
					return env.Data
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("timed out waiting for expected sync target states")
		return nil
	}

	// Both A and B synced to V2.
	targets := waitTargets(func(list []certsync.Target) bool {
		return len(list) == 2 &&
			list[0].State == certsync.StateSynced && list[0].VerifiedVersionID != nil && *list[0].VerifiedVersionID == v2 &&
			list[1].State == certsync.StateSynced && list[1].VerifiedVersionID != nil && *list[1].VerifiedVersionID == v2
	})
	var targetB string
	for _, tg := range targets {
		if tg.ServerID == srvB {
			targetB = tg.ID
		}
	}

	// 2. Take B offline, publish V3 -> A synced to V3, B fails retaining verified V2!
	fakeRem.mu.Lock()
	fakeRem.offline[srvB] = true
	fakeRem.mu.Unlock()
	v3 := publishWF06("wf06-v3")

	targets = waitTargets(func(list []certsync.Target) bool {
		var aOK, bOK bool
		for _, tg := range list {
			if tg.ServerID == srvA && tg.State == certsync.StateSynced && tg.VerifiedVersionID != nil && *tg.VerifiedVersionID == v3 {
				aOK = true
			}
			if tg.ServerID == srvB && tg.State == certsync.StateFailed && tg.VerifiedVersionID != nil && *tg.VerifiedVersionID == v2 && tg.Reason != nil && *tg.Reason == certsync.ReasonServerOffline {
				bOK = true
			}
		}
		return aOK && bOK
	})

	// 3. Publish V4 while B is still offline, then bring B online and retry B individually -> B gets V4!
	v4 := publishWF06("wf06-v4")
	targets = waitTargets(func(list []certsync.Target) bool {
		var aOK, bOK bool
		for _, tg := range list {
			if tg.ServerID == srvA && tg.State == certsync.StateSynced && tg.VerifiedVersionID != nil && *tg.VerifiedVersionID == v4 {
				aOK = true
			}
			if tg.ServerID == srvB && tg.State == certsync.StateFailed && tg.VerifiedVersionID != nil && *tg.VerifiedVersionID == v2 {
				bOK = true
			}
		}
		return aOK && bOK
	})
	var failedBTaskID string
	for _, tg := range targets {
		if tg.ServerID == srvB && tg.LastTaskID != nil {
			failedBTaskID = *tg.LastTaskID
		}
	}

	fakeRem.mu.Lock()
	fakeRem.offline[srvB] = false
	fakeRem.mu.Unlock()
	st, b = call("POST", "/certificates/"+certID+"/sync-targets/"+targetB+"/sync", map[string]any{
		"revision": 1, "version_id": v4, "retry_of": failedBTaskID,
	}, uuid.NewString())
	if st != 202 {
		t.Fatalf("retry B: %d %s", st, b)
	}
	var retryEnv struct {
		Data certsync.TaskReceipt `json:"data"`
	}
	_ = json.Unmarshal(b, &retryEnv)

	waitTargets(func(list []certsync.Target) bool {
		for _, tg := range list {
			if tg.ServerID == srvB {
				return tg.State == certsync.StateSynced && tg.VerifiedVersionID != nil && *tg.VerifiedVersionID == v4
			}
		}
		return false
	})

	// Cross-check task detail, server read-only endpoint, zero workloads, and no secret leaks!
	st, b = call("GET", "/tasks/"+retryEnv.Data.TaskID, nil, "")
	if st != 200 || strings.Contains(string(b), "PRIVATE KEY") || !strings.Contains(string(b), `"action":"certificate_sync"`) || !strings.Contains(string(b), `"workload_id":null`) {
		t.Fatalf("unexpected task detail: %d %s", st, b)
	}
	st, b = call("GET", "/servers/"+srvB+"/certificate-sync-targets", nil, "")
	if st != 200 || !strings.Contains(string(b), "/opt/edge-b/cert/example.com") {
		t.Fatalf("unexpected server sync targets: %d %s", st, b)
	}
	st, b = call("GET", "/workloads", nil, "")
	if st != 200 || !strings.Contains(string(b), `"data":[]`) {
		t.Fatalf("expected zero workloads, got %d %s", st, b)
	}
	_ = sql.ErrNoRows
}
