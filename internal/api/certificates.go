package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kongshan4219/stackpier/internal/certificate"
	"github.com/kongshan4219/stackpier/internal/certificate/issuance"
	"github.com/kongshan4219/stackpier/internal/cloudflare"
)

func RegisterCertificateRoutes(mux *http.ServeMux, s *certificate.Service) {
	register := func(method, path string, f http.HandlerFunc) {
		mux.HandleFunc(method+" /api/v1/"+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			f(w, r)
		})
	}
	get := func(path string, fn func(*http.Request) (any, error)) {
		register("GET", path, func(w http.ResponseWriter, r *http.Request) {
			v, e := fn(r)
			if e != nil {
				WriteError(w, e)
				return
			}
			WriteData(w, 200, v)
		})
	}
	get("certificate-settings", func(r *http.Request) (any, error) { return s.Settings(r.Context()) })
	get("certificate-requests/{key}", func(r *http.Request) (any, error) { return s.Request(r.Context(), r.PathValue("key")) })
	get("cloudflare/credentials/{id}", func(r *http.Request) (any, error) { return s.Issuer().Credentials.Get(r.Context(), r.PathValue("id")) })
	get("certificate-accounts/{id}", func(r *http.Request) (any, error) { return s.Issuer().GetAccount(r.Context(), r.PathValue("id")) })
	get("certificate-accounts/terms", func(r *http.Request) (any, error) {
		env := r.URL.Query().Get("environment")
		if len(r.URL.Query()) != 1 || len(r.URL.Query()["environment"]) != 1 {
			return nil, invalidParameter("environment")
		}
		terms, e := s.Issuer().Terms(r.Context(), env)
		return map[string]string{"terms_url": terms, "environment": env}, e
	})
	get("certificate-runs/{id}", func(r *http.Request) (any, error) { return s.RunDetail(r.Context(), r.PathValue("id")) })
	get("certificates/{id}", func(r *http.Request) (any, error) { return s.Detail(r.Context(), r.PathValue("id")) })
	get("certificates/{id}/versions/{version_id}", func(r *http.Request) (any, error) {
		return s.Version(r.Context(), r.PathValue("id"), r.PathValue("version_id"))
	})
	register("GET", "cloudflare/credentials", func(w http.ResponseWriter, r *http.Request) {
		v, e := s.Issuer().Credentials.List(r.Context())
		certificateList(w, v, len(v), e)
	})
	register("GET", "cloudflare/credentials/{id}/zones", func(w http.ResponseWriter, r *http.Request) {
		v, e := s.Issuer().Credentials.Zones(r.Context(), r.PathValue("id"))
		certificateList(w, v, len(v), e)
	})
	register("GET", "certificate-accounts", func(w http.ResponseWriter, r *http.Request) {
		v, e := s.Issuer().ListAccounts(r.Context())
		certificateList(w, v, len(v), e)
	})
	register("GET", "certificate-runs", func(w http.ResponseWriter, r *http.Request) {
		f, e := certificateFilter(r, "certificate_id action status from to")
		if e != nil {
			WriteError(w, e)
			return
		}
		v, total, e := s.Runs(r.Context(), f)
		certificateList(w, v, total, e)
	})
	register("GET", "certificates", func(w http.ResponseWriter, r *http.Request) {
		f, e := certificateFilter(r, "q source validity needs_attention")
		if e != nil {
			WriteError(w, e)
			return
		}
		v, summary, e := s.List(r.Context(), f)
		if e != nil {
			WriteError(w, e)
			return
		}
		writeJSON(w, 200, map[string]any{"data": v, "meta": map[string]any{"total": summary.Total, "summary": summary}})
	})
	register("GET", "certificates/{id}/versions", func(w http.ResponseWriter, r *http.Request) {
		f, e := certificateFilter(r, "")
		if e != nil {
			WriteError(w, e)
			return
		}
		v, e := s.Versions(r.Context(), r.PathValue("id"))
		total := len(v)
		from := min(f.Offset, total)
		certificateList(w, v[from:from+min(f.Limit, total-from)], total, e)
	})
	register("GET", "certificates/{id}/versions/{version_id}/fullchain", func(w http.ResponseWriter, r *http.Request) {
		data, e := s.Fullchain(r.Context(), r.PathValue("id"), r.PathValue("version_id"))
		if e != nil {
			WriteError(w, e)
			return
		}
		w.Header().Set("Content-Type", "application/x-pem-file")
		w.Header().Set("Content-Disposition", `attachment; filename="fullchain.pem"`)
		_, _ = w.Write(data)
	})
	register("PUT", "certificate-settings", func(w http.ResponseWriter, r *http.Request) {
		var in certificate.SettingsInput
		if !decodeCertificate(w, r, &in, "check_time webhook_ids revision") {
			return
		}
		result, e := s.UpdateSettings(r.Context(), r.Header.Get("Idempotency-Key"), in)
		certificateReply(w, result, e)
	})
	for _, op := range []struct{ method, path, action, fields string }{
		{"POST", "cloudflare/credentials", "credential_create", "name api_token enabled note"},
		{"PATCH", "cloudflare/credentials/{id}", "credential_update", "name api_token enabled note revision"},
		{"DELETE", "cloudflare/credentials/{id}", "credential_delete", ""},
		{"POST", "cloudflare/credentials/{id}/verify", "verify", "revision"},
		{"POST", "certificate-accounts", "account_register", "name email environment terms_url"},
		{"PATCH", "certificate-accounts/{id}", "account_update", "name email enabled revision"},
		{"DELETE", "certificate-accounts/{id}", "account_delete", ""},
	} {
		register(op.method, op.path, func(w http.ResponseWriter, r *http.Request) {
			key, id := r.Header.Get("Idempotency-Key"), r.PathValue("id")
			var revision int
			var err error
			if op.method == "DELETE" {
				revision, err = parseMinIntQueryParam(r.URL.Query(), "revision", 0, 1)
				if err != nil || revision == 0 || len(r.URL.Query()) != 1 || r.ContentLength != 0 {
					WriteError(w, invalidParameter("revision"))
					return
				}
			}
			if strings.HasPrefix(op.action, "account_") {
				in := issuance.AccountInput{Revision: int64(revision)}
				if op.fields != "" && !decodeCertificate(w, r, &in, op.fields) {
					return
				}
				result, e := s.Account(r.Context(), key, op.action, id, in)
				certificateReply(w, result, e)
			} else {
				in := cloudflare.Input{Revision: int64(revision)}
				if op.fields != "" && !decodeCertificate(w, r, &in, op.fields) {
					return
				}
				result, e := s.Credential(r.Context(), key, op.action, id, in)
				certificateReply(w, result, e)
			}
		})
	}
	const definition = "name primary_domain additional_domains key_algorithm account_id default_credential_id dns_bindings auto_renew renew_before_days"
	const pem = "fullchain_pem cert_pem chain_pem private_key_pem"
	for _, op := range []struct {
		path, action, fields string
		preview              bool
	}{
		{"certificates", "issue", definition + " directory_name", true},
		{"certificates/import", "import", pem + " name directory_name", true},
		{"certificates/{id}/configure", "configure", definition + " revision", true},
		{"certificates/{id}/check", "check", "revision", false},
		{"certificates/{id}/renew", "renew", "revision", true},
		{"certificates/{id}/import", "import", pem + " revision", true},
		{"certificates/{id}/restore", "restore", "revision version_id", true},
		{"certificates/{id}/delete", "delete", "revision", true},
		{"certificates/{id}/versions/{version_id}/delete", "delete_version", "revision", true},
		{"certificate-runs/{id}/retry", "retry", "revision stage", false},
		{"certificate-runs/{id}/reconcile", "reconcile", "revision stage", false},
	} {
		for _, preview := range []bool{true, false} {
			path, fields := op.path, op.fields
			if preview {
				if !op.preview {
					continue
				}
				path += "/preview"
			} else if op.preview {
				fields += " confirm_token"
				if op.action == "delete" {
					fields += " confirm_directory_name"
				}
			}
			register("POST", path, func(w http.ResponseWriter, r *http.Request) {
				var in certificate.Input
				if !decodeCertificate(w, r, &in, fields) {
					return
				}
				if op.action == "delete_version" {
					in.VersionID = r.PathValue("version_id")
				}
				id := r.PathValue("id")
				if id != "" && in.Revision < 1 {
					WriteError(w, invalidParameter("revision"))
					return
				}
				if preview {
					v, e := s.Preview(r.Context(), op.action, id, in)
					if e != nil {
						WriteError(w, e)
						return
					}
					WriteData(w, 200, v)
					return
				}
				result, e := s.Submit(r.Context(), r.Header.Get("Idempotency-Key"), op.action, id, in)
				certificateReply(w, result, e)
			})
		}
	}
}

func certificateReply(w http.ResponseWriter, result certificate.Reply, err error) {
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteData(w, result.Status, result.Data)
}

func certificateList[T any](w http.ResponseWriter, v []T, total int, err error) {
	if err != nil {
		WriteError(w, err)
		return
	}
	WriteList(w, 200, v, total)
}

// Only accept the exact fields for this action. Do not echo an unknown field
// name: a malformed import may contain private data in place of a JSON key.
func decodeCertificate(w http.ResponseWriter, r *http.Request, dst any, fields string) bool {
	if r.URL.RawQuery != "" {
		WriteError(w, invalidParameter("query"))
		return false
	}
	var obj map[string]json.RawMessage
	if e := DecodeJSON(w, r, &obj); e != nil {
		WriteError(w, e)
		return false
	}
	allowed := strings.Fields(fields)
	for k, v := range obj {
		if !slices.Contains(allowed, k) || string(v) == "null" {
			WriteError(w, invalidParameter("body"))
			return false
		}
	}
	raw, _ := json.Marshal(obj)
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(dst) != nil {
		WriteError(w, invalidParameter("body"))
		return false
	}
	return true
}

func certificateFilter(r *http.Request, fields string) (certificate.Filter, error) {
	q := r.URL.Query()
	f := certificate.Filter{Q: q.Get("q"), Source: q.Get("source"), Validity: q.Get("validity"), CertificateID: q.Get("certificate_id"), Status: q.Get("status"), Action: q.Get("action")}
	allowed := strings.Fields(fields + " limit offset")
	for k, v := range q {
		if len(v) != 1 || !slices.Contains(allowed, k) {
			return f, invalidParameter("query")
		}
	}
	var err error
	if f.Limit, err = parseBoundedIntQueryParam(q, "limit", 50, 1, 200); err != nil {
		return f, err
	}
	if f.Offset, err = parseMinIntQueryParam(q, "offset", 0, 0); err != nil {
		return f, err
	}
	if q.Has("needs_attention") {
		raw := q.Get("needs_attention")
		if raw != "true" && raw != "false" {
			return f, invalidParameter("needs_attention")
		}
		b, _ := strconv.ParseBool(raw)
		f.Attention = &b
	}
	for k, v := range map[string]*time.Time{"from": &f.From, "to": &f.To} {
		if q.Has(k) {
			*v, err = time.Parse(time.RFC3339, q.Get(k))
			if err != nil {
				return f, invalidParameter(k)
			}
		}
	}
	if !f.To.IsZero() && f.From.After(f.To) {
		return f, invalidParameter("to")
	}
	return f, nil
}
