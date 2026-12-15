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
	for _, action := range []string{"template-preview", "recover-template"} {
		mux.HandleFunc("POST "+record+"/"+action, func(w http.ResponseWriter, req *http.Request) {
			var in workload.TemplateRecovery
			if err := DecodeJSON(w, req, &in); err != nil {
				WriteError(w, err)
				return
			}
			result, err := ops.RecoverTemplate(req.Context(), req.PathValue("id"), in, action == "template-preview")
			if err != nil {
				WriteError(w, err)
				return
			}
			code := 200
			if action == "recover-template" {
				code = 202
			}
			WriteData(w, code, result)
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
	for _, op := range []string{"cleanup-preview", "cleanup"} {
		mux.HandleFunc("POST "+instance+"/restore/"+op, func(w http.ResponseWriter, req *http.Request) {
			var in struct {
				Token string `json:"confirm_token"`
			}
			if req.ContentLength != 0 {
				if err := DecodeJSON(w, req, &in); err != nil {
					WriteError(w, err)
					return
				}
			}
			result, err := ops.CleanRestore(req.Context(), req.PathValue("id"), in.Token, op == "cleanup-preview")
			if err != nil {
				WriteError(w, err)
				return
			}
			WriteData(w, 200, result)
		})
	}
	mux.HandleFunc("GET "+template+"/versions/{version}/backup-definition", func(w http.ResponseWriter, req *http.Request) {
		v, err := strconv.ParseInt(req.PathValue("version"), 10, 64)
		if err != nil || v < 1 {
			WriteError(w, invalidParameter("version"))
			return
		}
		d, err := ops.Definition(req.Context(), req.PathValue("template_id"), v)
		if err != nil && d.Reason == "" {
			WriteError(w, err)
			return
		}
		WriteData(w, 200, d)
	})
	for _, action := range []string{"preview", "enable"} {
		mux.HandleFunc("POST "+template+"/backup-definition/"+action, func(w http.ResponseWriter, req *http.Request) {
			var input workload.EnableBackup
			if err := DecodeJSON(w, req, &input); err != nil {
				WriteError(w, err)
				return
			}
			d, err := ops.EnableBackupDefinition(req.Context(), req.PathValue("template_id"), input, action == "preview")
			if err != nil {
				WriteError(w, err)
				return
			}
			WriteData(w, 200, d)
		})
	}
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
