package workload

import (
	"context"
	"encoding/json"
	"io"
	"strings"

	"github.com/kongshan4219/stackpier/internal/artifact"
	"github.com/kongshan4219/stackpier/internal/backup"
)

func (o *Operations) disasterInput(ctx context.Context, id string) (json.RawMessage, map[string]string, error) {
	rd, err := o.library.Open(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	defer rd.Close()
	if rd.Record.ContentMode != "disaster" {
		return nil, nil, incompatible("source_unverified")
	}
	f, err := rd.OpenFile("deployment", "config.json")
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 16<<20+1))
	if err != nil {
		return nil, nil, err
	}
	var config disasterConfiguration
	if len(raw) > 16<<20 || json.Unmarshal(raw, &config) != nil || len(config.Spec) == 0 || config.Env == nil {
		return nil, nil, incompatible("source_unverified")
	}
	return config.Spec, config.Env, nil
}

type TemplateRecovery struct {
	Name  string `json:"template_name"`
	Token string `json:"confirm_token"`
}

func (o *Operations) RecoverTemplate(ctx context.Context, id string, input TemplateRecovery, preview bool) (any, error) {
	if input.Name == "" {
		return nil, validationError("template_name", "required", "请指定新的模板名称")
	}
	record, err := o.library.Record(ctx, id)
	if err != nil {
		return nil, err
	}
	scope := map[string]any{"backup_id": id, "template_name": input.Name, "version": record.Version, "manifest_digest": record.ManifestDigest, "format_id": record.FormatID, "revision": record.Revision}
	reason := ""
	candidate, err := o.workloads.templates.PreviewUpload(ctx, input.Name)
	if err != nil || candidate.Confirm || candidate.Token == "" || input.Name == record.TemplateName {
		reason = "template_in_use"
	}
	if record.ContentMode != "disaster" || record.Status != "available" {
		reason = "snapshot_missing"
	}
	if reason == "" {
		rd, err := o.library.Open(ctx, id)
		if err != nil {
			reason = "source_unverified"
		} else {
			entries := recoveryFiles(rd)
			rd.Close()
			if len(entries) == 0 {
				reason = "snapshot_missing"
			}
			scope["files"] = entries
		}
	}
	if preview {
		var blockers []map[string]any
		if reason != "" {
			blockers = append(blockers, map[string]any{"reason": reason})
		}
		return backup.Preview("recover_template", scope, blockers, []map[string]any{{"reason": "program_review_required"}, {"reason": "plaintext_configuration"}}), nil
	}
	if reason != "" {
		return nil, projectConflict(reason)
	}
	if err = backup.Confirm("recover_template", scope, input.Token); err != nil {
		return nil, err
	}
	op, err := o.library.StartOperation(ctx, "recover_template", id, func(ctx context.Context) (string, error) {
		rd, err := o.library.Open(ctx, id)
		if err != nil {
			return "", err
		}
		defer rd.Close()
		if rd.Record.ManifestDigest != record.ManifestDigest || rd.Record.Revision != record.Revision {
			return "", stalePreview()
		}
		return o.workloads.templates.RecoverTemplate(ctx, input.Name, id, record.ManifestDigest, recoveryFiles(rd), func(rel string) (io.ReadCloser, error) {
			return rd.OpenFile("deployment", "template/"+rel)
		})
	})
	return map[string]string{"operation_id": op}, err
}

func recoveryFiles(rd *backup.Reader) []artifact.Entry {
	items := []artifact.Entry{}
	for _, e := range rd.Deployment {
		rel, ok := strings.CutPrefix(e.Path, "template/")
		if !ok {
			continue
		}
		items = append(items, artifact.Entry{Path: rel, Type: e.Type, Mode: e.Mode, SHA: e.SHA256})
	}
	return items
}
