package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupV3UpgradePreservesV11Data(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v11.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = old.Exec(strings.Join(m6Schemas[:11], "\n") + `
 INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,use_sudo,status,created_at,updated_at,host_key_fingerprint)
 VALUES('srv1','host1','192.0.2.1','root','password','sec',0,'online','t','t','SHA256:fp');
 INSERT INTO project_templates(template_name,template_id) VALUES('app','5d2d2329-72ad-4a4a-ae4c-51cb5618122b');
 INSERT INTO workloads(id,server_id,template_id,slug,name,type,spec_json,desired_state,created_at,updated_at)
 SELECT 'wl1','srv1',template_id,'app','app','docker_compose','{}','running','t','t' FROM project_templates;
 INSERT INTO backup_stores(id,role,destination_id,root,device,mount_point,format_version,applied_sequence,applied_digest,status)
 VALUES('st-primary','primary','','/backups/primary','dev1','/',2,1,'aa','ready'),
       ('st-ext','mount','ext1','/backups/ext1','dev2','/mnt/ext1',2,0,'','ready');
 INSERT INTO workload_backups(id,source_kind,workload_id,server_id,template_id,version,manifest_digest,size_bytes,entry_count,status,saved_at,metadata_json)
 VALUES('bk1','workload','wl1','srv1','5d2d2329-72ad-4a4a-ae4c-51cb5618122b',1,'` + strings.Repeat("a", 64) + `',128,2,'available','t','{}');
 INSERT INTO backup_objects(id,kind,store_id,relative_path,digest,size_bytes,status,created_at)
 VALUES('obj-p','original','st-primary','manual/b/bk1','` + strings.Repeat("b", 64) + `',128,'available','t'),
       ('obj-e','copy','st-ext','st-primary/obj-e','` + strings.Repeat("c", 64) + `',128,'available','t');
 INSERT INTO backup_batches(id,plan_revision,trigger,status,snapshot_json,created_at)
 VALUES('bat1',1,'manual','succeeded','{}','t');
 `); err != nil {
		old.Close()
		t.Fatal(err)
	}
	if err = old.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var ok bool
	if err = db.QueryRow(`SELECT schema_version=12
 AND (SELECT backup_cache_root='' AND backup_local_stream=0 FROM servers WHERE id='srv1')
 AND (SELECT storage_tier='primary' AND recovery_point='' AND compression='' FROM backup_objects WHERE id='obj-p')
 AND (SELECT storage_tier='legacy' FROM backup_objects WHERE id='obj-e')
 AND (SELECT compression='gzip' AND storage_mode='single' AND cleanup_state='clean' FROM workload_backups WHERE id='bk1')
 AND (SELECT storage_mode='single' AND stage_metrics_json='{}' FROM backup_batches WHERE id='bat1')
 FROM stackpier_metadata`).Scan(&ok); err != nil || !ok {
		t.Fatalf("v12 migration check failed: ok=%v err=%v", ok, err)
	}
	if _, err = db.Exec(`INSERT INTO backup_stores(id,role,destination_id,root,device,mount_point,format_version)
 VALUES('st-ind','independent','__independent__','/backups/ind','dev3','/',4),
       ('st-ro','legacy_readonly','old-ro','/backups/ro','dev4','/',2)`); err != nil {
		t.Fatalf("insert new store roles failed: %v", err)
	}
	if _, err = db.Exec(`INSERT INTO workload_backup_configs(workload_id,revision,compression,cache_enabled,max_bytes,export_timeout_sec,archive_timeout_sec,updated_at)
 VALUES('wl1',1,'none',1,53687091200,7200,14400,'t')`); err != nil {
		t.Fatalf("insert workload_backup_configs failed: %v", err)
	}
}
