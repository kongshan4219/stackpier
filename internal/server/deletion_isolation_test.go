package server

import (
	"database/sql"
	"encoding/json"
	"slices"
	"testing"
	"testing/synctest"
	"time"
)

func TestDeletionReceiptClock(t *testing.T) {
	for _, result := range []string{"records_only", "uninstalled", "no_remote_work"} {
		t.Run(result, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, m := deletionFixture(t)
				if result == "no_remote_work" {
					if _, err := s.repo.db.Exec("UPDATE workloads SET remote_touched=0"); err != nil {
						t.Fatal(err)
					}
				}
				id := submit(t, s, result == "records_only")
				for _, elapsed := range []time.Duration{0, 9 * time.Minute} {
					time.Sleep(elapsed)
					got, err := json.Marshal(completed(t, s, id))
					if err != nil || string(got) != `{"status":"succeeded","result":"`+result+`"}` {
						t.Fatal(string(got), err)
					}
				}
				if result != "uninstalled" && len(m.calls) != 0 {
					t.Fatal(m.calls)
				}
				time.Sleep(time.Minute)
				if _, err := s.Deletions().Result(t.Context(), id); err == nil {
					t.Fatal("read extended the receipt lifetime")
				}
			})
		})
	}
}

// Capture every column of each protected row, including blobs. Do not print
// the captured data in a failure message.
func captureRows(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range pointers {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(data))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func TestServerDeletionIsolatesCredentialsHistoryAndVolumeOwnership(t *testing.T) {
	for _, mode := range []string{"uninstalled", "records_only"} {
		t.Run(mode, func(t *testing.T) {
			s, m := deletionFixture(t)
			db := s.repo.db
			_, err := db.Exec(`UPDATE servers SET ssh_secret='credential-'||id,ssh_passphrase='pass-'||id,host_key_fingerprint='host-'||id;
 INSERT INTO project_templates(template_name,template_id) VALUES('only-a','9f13ef79-e235-4d2f-9137-3eb9bb1a0e76');
 INSERT INTO template_versions(template_id,version,manifest_sha256,state)
 SELECT template_id,1,'digest-'||template_name,'complete' FROM project_templates;
 UPDATE workloads SET template_id='9f13ef79-e235-4d2f-9137-3eb9bb1a0e76' WHERE id='2';
 INSERT INTO workloads(id,server_id,template_id,slug,name,type,spec_json,desired_state,created_at,updated_at,remote_touched)
 VALUES('b-app','b','c6572176-649e-498a-887f-59eaaef6ef5d','app1','secondary','binary','{}','running','','',1);
 UPDATE workloads SET config_revision=2,env_json=json_object('TOKEN','new-'||server_id),runtime_json=json_object('SyncTask','attempt-'||server_id),deployed_version=1,synced_version=1 WHERE slug='app1';
 INSERT INTO workload_env_history SELECT server_id,slug,id,1,cast('old-'||id AS BLOB) FROM workloads WHERE slug='app1';
 INSERT INTO workload_env_history SELECT server_id,slug,id,2,cast('new-'||id AS BLOB) FROM workloads WHERE slug='app1';
 INSERT INTO recovery_version_refs SELECT id,template_id,1 FROM workloads WHERE slug='app1';
 INSERT INTO tasks(id,server_id,workload_id,template_id,action,status,output,created_at)
 SELECT 'attempt-'||server_id,server_id,id,template_id,'deploy','failed','output-'||id,'' FROM workloads WHERE slug='app1';
 INSERT INTO task_executions SELECT id,workload_id,json_object('value','input-'||id),'' FROM tasks WHERE workload_id IS NOT NULL;
 INSERT INTO metric_samples(server_id,collected_at,cpu_percent,load_1,load_5,load_15,mem_used_bytes,mem_total_bytes,disk_used_bytes,disk_total_bytes,uptime_sec)
 SELECT id,'time-'||id,11,1,2,3,4,5,6,7,8 FROM servers;
 INSERT INTO docker_volumes(id,server_id,endpoint,engine_id,name,first_seen_at,last_seen_at,state,state_at) VALUES('vb','b','e','engine','volume','','','unused','');
 INSERT INTO docker_volume_roles SELECT server_id,endpoint,engine_id,name,'managed' FROM docker_volumes;
 INSERT INTO docker_volume_delete_results(volume_id,result,recorded_at) SELECT id,'failed','' FROM docker_volumes;
 INSERT INTO docker_volume_mounts SELECT id,'old-'||server_id,'app1','previous','same','cid','/data',0,'','' FROM docker_volumes;
 INSERT INTO compose_engine_history SELECT server_id,endpoint,engine_id FROM docker_volumes;`)
			if err != nil {
				t.Fatal(err)
			}
			scopes := map[string]string{
				"servers": "id='b'", "workloads": "server_id='b'", "tasks": "server_id='b'", "task_executions": "task_id='attempt-b'",
				"workload_env_history": "server_id='b'", "metric_samples": "server_id='b'", "recovery_version_refs": "workload_id='b-app'",
				"docker_volumes": "server_id='b'", "docker_volume_delete_results": "volume_id='vb'", "docker_volume_mounts": "volume_id='vb'",
				"docker_volume_roles": "server_id='b'", "compose_engine_history": "server_id='b'", "project_templates": "1", "template_versions": "1",
			}
			before := map[string][]string{}
			for table, where := range scopes {
				all := "SELECT * FROM " + table
				before[table] = captureRows(t, db, all+" WHERE "+where)
				if len(before[table]) == 0 || where != "1" && len(captureRows(t, db, all)) <= len(before[table]) {
					t.Fatal("empty control", table)
				}
			}
			id := submit(t, s, mode == "records_only")
			if got := completed(t, s, id).(receipt); got.Result != mode || mode == "records_only" && len(m.calls) != 0 {
				t.Fatal(got, m.calls)
			}
			for table, want := range before {
				if !slices.Equal(captureRows(t, db, "SELECT * FROM "+table), want) {
					t.Errorf("%s: retained A data or changed B data", table)
				}
			}
			if len(captureRows(t, db, "PRAGMA foreign_key_check")) != 0 {
				t.Fatal("orphaned references")
			}
			if _, err := db.Exec(`INSERT INTO servers(id,name,host,username,auth_type,ssh_secret,created_at,updated_at) VALUES('replacement','Alpha','a','root','password','fresh','','')`); err != nil {
				t.Fatal(err)
			}
			if len(captureRows(t, db, `SELECT * FROM servers WHERE id='replacement' AND host_key_fingerprint='' AND ssh_passphrase=''`)) != 1 {
				t.Fatal("replacement inherited trust")
			}
			for table, where := range scopes {
				if table == "servers" || where == "1" {
					continue
				}
				if !slices.Equal(captureRows(t, db, "SELECT * FROM "+table), before[table]) {
					t.Errorf("%s inherited by replacement", table)
				}
			}
		})
	}
}
