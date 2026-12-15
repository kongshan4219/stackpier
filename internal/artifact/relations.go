package artifact

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/kongshan4219/stackpier/internal/clock"
)

// The database carries its source ID. Its counterpart and the association
// digests live beside the templates, outside the installer's rollback set.
type relationBook struct {
	Active    string
	Templates map[string]relationProof
	Checksum  string
	source    string
}

type relationProof struct {
	Source   string
	Required map[string]string
	Pending  bool
	Initial  map[string]string `json:",omitempty"`
}

func (b relationBook) digest() string {
	b.Checksum = ""
	return fingerprint(b)
}

// SetRestoreCheck is only wired on the startup consuming the restore marker.
// An ordinary restart, index repair or new deployment cannot lift a restriction.
func (p *Projects) SetRestoreCheck(check func(context.Context, string, string) bool) {
	p.restoreCheck = check
}

func (p *Projects) relationFile() string { return filepath.Join(p.private, "relations.json") }

// Exclude observations (including Compose service status) and secrets. Include
// the instance identity, target, configuration revision and publication receipts.
func relationMembers(ctx context.Context, q scopeReader, name string) (map[string]string, []string, error) {
	var data []byte
	err := q.QueryRowContext(ctx, `SELECT json_group_object(w.id,json_array(
 w.server_id,w.slug,w.type,s.host,s.port,s.username,s.managed_root,s.host_key_fingerprint,
 w.compose_endpoint,w.compose_engine_id,w.remote_touched,w.config_revision,w.deployed_revision,
 w.deployed_version,w.synced_version,json_remove(w.runtime_json,'$.Services')) ORDER BY w.id)
 FROM workloads w LEFT JOIN servers s ON s.id=w.server_id WHERE w.template_id=?`, name).Scan(&data)
	if err != nil {
		return nil, nil, err
	}
	var rows map[string]json.RawMessage
	if err = json.Unmarshal(data, &rows); err != nil {
		return nil, nil, err
	}
	members := make(map[string]string, len(rows))
	ids := make([]string, 0, len(rows))
	for id, row := range rows {
		members[checksum([]byte(id))] = checksum(row)
		ids = append(ids, id)
	}
	return members, ids, nil
}

type relationTemplate struct {
	key      string
	label    string
	verified bool
}

func (p *Projects) relationTemplates(ctx context.Context) (map[string]relationTemplate, error) {
	rows, err := p.db.QueryContext(ctx, "SELECT template_name,template_id,deployment_relations_verified FROM project_templates")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	templates := map[string]relationTemplate{}
	for rows.Next() {
		var name, id string
		var verified bool
		if err = rows.Scan(&name, &id, &verified); err != nil {
			return nil, err
		}
		templates[id] = relationTemplate{label: name, key: checksum([]byte("template_id\x00" + id)), verified: verified}
	}
	return templates, rows.Err()
}

func (p *Projects) loadRelationBook(lastRun string) (relationBook, bool, error) {
	var book relationBook
	path := p.relationFile()
	_, _, err := checkNode(path, false, p.mount)
	if os.IsNotExist(err) {
		return relationBook{Templates: map[string]relationProof{}}, lastRun != "", nil
	}
	if err != nil {
		return book, false, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return book, false, err
	}
	if json.Unmarshal(raw, &book) != nil || book.Checksum != book.digest() || book.Templates == nil {
		// Keep the invalid record for inspection. It cannot establish trust.
		err = durableMove(path, path+".invalid-"+uuid.NewString())
		return relationBook{Templates: map[string]relationProof{}}, true, err
	}
	// A different database after an unclean exit may omit changes made since
	// the last checkpoint. Never use the pre-crash proof for that restore.
	if book.Active != "" && (p.restoreCheck != nil || book.Active != lastRun) {
		return relationBook{Templates: map[string]relationProof{}}, true, nil
	}
	return book, false, nil
}

func (p *Projects) openRelations(ctx context.Context) error {
	var source, lastRun string
	err := p.db.QueryRowContext(ctx, "SELECT value FROM system_settings WHERE key='relations-source'").Scan(&source)
	if errors.Is(err, sql.ErrNoRows) {
		source = uuid.NewString()
		_, err = p.db.ExecContext(ctx, "INSERT INTO system_settings VALUES('relations-source',?,?)", source, clock.FormatRFC3339(clock.Now()))
	}
	if err != nil {
		return err
	}
	err = p.db.QueryRowContext(ctx, "SELECT value FROM system_settings WHERE key='relations-run'").Scan(&lastRun)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	book, lost, err := p.loadRelationBook(lastRun)
	if err != nil {
		return err
	}
	book.source = checksum([]byte(source))
	interrupted := book.Active != ""
	templates, err := p.relationTemplates(ctx)
	if err != nil {
		return err
	}
	for name, template := range templates {
		key, verified := template.key, template.verified
		proof, known := book.Templates[key]
		// Import the name-keyed proof from a pre-UUID checkpoint once.
		if !known {
			legacy := checksum([]byte(template.label))
			proof, known = book.Templates[legacy]
			delete(book.Templates, legacy)
		}
		current, ids, err := relationMembers(ctx, p.db, name)
		if err != nil {
			return err
		}
		matches := known && proof.Source == book.source && maps.Equal(proof.Required, current)
		changed := known && (proof.Pending || !interrupted && !matches)
		if verified && (lost || p.restoreCheck != nil || changed) {
			if _, err = p.db.ExecContext(ctx, "UPDATE project_templates SET deployment_relations_verified=0 WHERE template_id=?", name); err != nil {
				return err
			}
			verified = false
		}
		if !verified && !interrupted && matches && p.restoreCheck != nil && p.blocked[gateName(name)] == "" {
			verified = p.verifyRelations(ctx, name, source, current, ids)
		}
		if verified {
			// Rebuild this entry from the live database only on clean shutdown.
			delete(book.Templates, key)
		} else {
			if interrupted && proof.Pending {
				proof.mergeChanges(current)
			}
			proof.Pending, proof.Initial = true, current
			book.Templates[key] = proof
		}
	}
	book.Active = uuid.NewString()
	_, err = p.db.ExecContext(ctx, "INSERT OR REPLACE INTO system_settings VALUES('relations-run',?,?)", book.Active, clock.FormatRFC3339(clock.Now()))
	if err != nil {
		return err
	}
	book.Checksum = book.digest()
	if err = atomicJSON(p.relationFile(), book); err != nil {
		return err
	}
	p.relations = &book
	return nil
}

func (p *Projects) verifyRelations(ctx context.Context, name, source string, expected map[string]string, ids []string) bool {
	for _, id := range ids {
		if !p.restoreCheck(ctx, name, id) {
			return false
		}
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return false
	}
	defer tx.Rollback()
	now, _, err := relationMembers(ctx, tx, name)
	if err != nil || !maps.Equal(now, expected) {
		return false
	}
	res, err := tx.ExecContext(ctx, `UPDATE project_templates SET deployment_relations_verified=1
 WHERE template_id=? AND deployment_relations_verified=0
 AND (SELECT value FROM system_settings WHERE key='relations-source')=?
 AND NOT EXISTS(SELECT 1 FROM tasks WHERE template_id=? AND status IN ('pending','running'))
 AND NOT EXISTS(SELECT 1 FROM task_version_refs WHERE template_id=?)
 AND NOT EXISTS(SELECT 1 FROM recovery_version_refs WHERE template_id=?)
 AND NOT EXISTS(SELECT 1 FROM workloads w JOIN server_deletions d ON d.server_id=w.server_id
                WHERE w.template_id=? AND d.status='running')`, name, source, name, name, name, name)
	if err != nil {
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n == 1 && tx.Commit() == nil
}

// Never replace a complete set with what a partial database happened to
// contain at startup. Only fold in changes made while serving that database.
func (r *relationProof) mergeChanges(current map[string]string) {
	if r.Required == nil {
		return
	}
	for id, digest := range current {
		if digest != r.Initial[id] {
			r.Required[id] = digest
		}
	}
	for id, digest := range r.Initial {
		if current[id] == "" && r.Required[id] == digest {
			delete(r.Required, id)
		}
	}
}

func (p *Projects) checkpointRelations() error {
	ctx := context.Background()
	templates, err := p.relationTemplates(ctx)
	if err != nil {
		return err
	}
	book := p.relations
	for name, template := range templates {
		key, verified := template.key, template.verified
		current, _, err := relationMembers(ctx, p.db, name)
		if err != nil {
			return err
		}
		proof := book.Templates[key]
		if verified {
			proof = relationProof{Source: book.source, Required: current}
		} else {
			proof.mergeChanges(current)
			proof.Pending, proof.Initial = true, nil
		}
		book.Templates[key] = proof
	}
	book.Active = ""
	book.Checksum = book.digest()
	return atomicJSON(p.relationFile(), book)
}
