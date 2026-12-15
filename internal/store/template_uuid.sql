-- v0.6.0. Preserve the existing primary keys and their composite foreign
-- keys while switching their values to UUIDs, including in-flight pins.
PRAGMA defer_foreign_keys=ON;
ALTER TABLE workloads ADD COLUMN legacy_template_name TEXT NOT NULL DEFAULT '';
UPDATE workloads SET legacy_template_name=template_name WHERE template_identity<>'uuid';
ALTER TABLE tasks RENAME COLUMN template_name TO template_id;
ALTER TABLE tasks ADD COLUMN template_name TEXT;
UPDATE tasks SET template_name=template_id, template_id=(
    SELECT template_id FROM project_templates WHERE template_name=tasks.template_id
) WHERE status IN ('pending','running') OR EXISTS(SELECT 1 FROM task_version_refs WHERE task_id=tasks.id);
UPDATE tasks SET template_name=template_id, template_id=NULL WHERE template_name IS NULL;
ALTER TABLE workloads RENAME COLUMN template_name TO template_id;
ALTER TABLE template_versions RENAME COLUMN template_name TO template_id;
ALTER TABLE task_version_refs RENAME COLUMN template_name TO template_id;
ALTER TABLE recovery_version_refs RENAME COLUMN template_name TO template_id;

-- Reserve a namespace that cannot appear in a directory name. A legacy
-- display name may itself look like another template's UUID.
UPDATE template_versions SET template_id=char(1)||template_id;
UPDATE template_versions SET template_id=(SELECT template_id FROM project_templates WHERE template_name=substr(template_versions.template_id,2));
UPDATE workloads SET template_id=(SELECT template_id FROM project_templates WHERE template_name=workloads.template_id);
UPDATE task_version_refs SET template_id=(SELECT template_id FROM project_templates WHERE template_name=task_version_refs.template_id);
UPDATE recovery_version_refs SET template_id=(SELECT template_id FROM project_templates WHERE template_name=recovery_version_refs.template_id);
DROP INDEX project_template_identity;
ALTER TABLE project_templates RENAME COLUMN template_id TO storage_id;
ALTER TABLE project_templates RENAME COLUMN template_name TO template_id;
ALTER TABLE project_templates RENAME COLUMN storage_id TO template_name;
ALTER TABLE project_templates ADD COLUMN legacy_directory INTEGER NOT NULL DEFAULT 0;
UPDATE project_templates SET template_id=char(1)||template_id;
UPDATE project_templates SET template_name=substr(template_id,2),template_id=template_name,legacy_directory=1;
CREATE UNIQUE INDEX project_template_display_name ON project_templates(template_name);
UPDATE stackpier_metadata SET schema_version=5 WHERE id=1;
