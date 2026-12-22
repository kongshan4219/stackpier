package api

import (
	"net/http"
	"strconv"

	"github.com/kongshan4219/stackpier/internal/backup"
	"github.com/kongshan4219/stackpier/internal/systemd"
	"github.com/kongshan4219/stackpier/internal/workload"
)

func RegisterBackupWorkloadRoutes(mux *http.ServeMux, r *systemd.Runtime, l *backup.Library) {
	const template = "/api/v1/project-templates/{template_id}"
	const instance = "/api/v1/workloads/{id}"
	const record = "/api/v1/workload-backups/{id}"
	ops := r.Operations
	if l != nil {
		mux.HandleFunc("GET /api/v1/backup-system/status", func(w http.ResponseWriter, req *http.Request) {
			st, err := l.SystemStatus(req.Context())
			if err != nil {
				WriteError(w, err)
				return
			}
			WriteData(w, 200, st)
		})
		mux.HandleFunc("POST /api/v1/backup-system/switch-v2/preview", func(w http.ResponseWriter, req *http.Request) {
			if req.ContentLength != 0 {
				if err := DecodeJSON(w, req, &struct{}{}); err != nil {
					WriteError(w, err)
					return
				}
			}
			p, err := l.PreviewSwitchV2(req.Context())
			if err != nil {
				WriteError(w, err)
				return
			}
			WriteData(w, 200, p)
		})
		mux.HandleFunc("POST /api/v1/backup-system/switch-v2", func(w http.ResponseWriter, req *http.Request) {
			var in backup.SwitchV2Input
			if err := DecodeJSON(w, req, &in); err != nil {
				WriteError(w, err)
				return
			}
			res, err := l.SwitchV2(req.Context(), in)
			if err != nil {
				WriteError(w, err)
				return
			}
			WriteData(w, 200, res)
		})
		mux.HandleFunc("GET "+template+"/backup-config", func(w http.ResponseWriter, req *http.Request) {
			view, err := l.TemplateBackupConfig(req.Context(), req.PathValue("template_id"))
			if err != nil {
				WriteError(w, err)
				return
			}
			WriteData(w, 200, view)
		})
		mux.HandleFunc("PUT "+template+"/backup-config", func(w http.ResponseWriter, req *http.Request) {
			var in backup.TemplateBackupConfigInput
			if err := DecodeJSON(w, req, &in); err != nil {
				WriteError(w, err)
				return
			}
			cfg, err := l.SaveTemplateBackupConfig(req.Context(), req.PathValue("template_id"), in)
			if err != nil {
				WriteError(w, err)
				return
			}
			WriteData(w, 200, cfg)
		})
		mux.HandleFunc("POST "+template+"/versions/{version}/backup-approval/preview", func(w http.ResponseWriter, req *http.Request) {
			v, err := strconv.ParseInt(req.PathValue("version"), 10, 64)
			if err != nil || v < 1 {
				WriteError(w, invalidParameter("version"))
				return
			}
			if req.ContentLength != 0 {
				if err := DecodeJSON(w, req, &struct{}{}); err != nil {
					WriteError(w, err)
					return
				}
			}
			p, err := l.PreviewTemplateApproval(req.Context(), req.PathValue("template_id"), v)
			if err != nil {
				WriteError(w, err)
				return
			}
			WriteData(w, 200, p)
		})
		mux.HandleFunc("POST "+template+"/versions/{version}/backup-approval", func(w http.ResponseWriter, req *http.Request) {
			v, err := strconv.ParseInt(req.PathValue("version"), 10, 64)
			if err != nil || v < 1 {
				WriteError(w, invalidParameter("version"))
				return
			}
			var in struct {
				ConfirmToken string `json:"confirm_token"`
			}
			if err := DecodeJSON(w, req, &in); err != nil {
				WriteError(w, err)
				return
			}
			rec, err := l.ApproveTemplateVersion(req.Context(), req.PathValue("template_id"), v, in.ConfirmToken)
			if err != nil {
				WriteError(w, err)
				return
			}
			WriteData(w, 200, rec)
		})
	}
	mux.HandleFunc("GET "+instance+"/restore", func(w http.ResponseWriter, req *http.Request) {
		s, err := ops.RestoreStatus(req.Context(), req.PathValue("id"))
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, 200, s)
	})
	mux.HandleFunc("POST "+instance+"/restore/verification", func(w http.ResponseWriter, req *http.Request) {
		var input workload.VerificationInput
		if err := DecodeJSON(w, req, &input); err != nil {
			WriteError(w, err)
			return
		}
		s, err := ops.VerifyRestore(req.Context(), req.PathValue("id"), input)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, 200, s)
	})
	mux.HandleFunc("POST "+instance+"/restore/reconcile", func(w http.ResponseWriter, req *http.Request) {
		if req.ContentLength != 0 {
			if err := DecodeJSON(w, req, &struct{}{}); err != nil {
				WriteError(w, err)
				return
			}
		}
		s, err := ops.ReconcileRestore(req.Context(), req.PathValue("id"))
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, 200, s)
	})
	mux.HandleFunc("GET "+instance+"/backup-options", func(w http.ResponseWriter, req *http.Request) {
		options, err := ops.BackupOptions(req.Context(), req.PathValue("id"))
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, 200, options)
	})
	mux.HandleFunc("GET "+record+"/restore-options", func(w http.ResponseWriter, req *http.Request) {
		options, err := ops.RestoreOptions(req.Context(), req.PathValue("id"))
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, 200, options)
	})
	mux.HandleFunc("POST "+instance+"/remove-preview", func(w http.ResponseWriter, req *http.Request) {
		p, err := ops.RemovePreview(req.Context(), req.PathValue("id"))
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, 200, p)
	})
}
