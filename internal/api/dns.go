package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/kongshan4219/stackpier/internal/dns"
)

func RegisterDNSRoutes(mux *http.ServeMux, s *dns.Service) {
	register := func(method, path string, f http.HandlerFunc) {
		mux.HandleFunc(method+" /api/v1/"+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			f(w, r)
		})
	}

	const base = "cloudflare/credentials/{id}/zones/{zone_id}/records"

	register("GET", base, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		for k, v := range q {
			if len(v) != 1 || (k != "type" && k != "q") {
				WriteError(w, invalidParameter("query"))
				return
			}
		}
		res, err := s.ListRecords(r.Context(), r.PathValue("id"), r.PathValue("zone_id"), dns.ListFilter{
			Type: q.Get("type"),
			Q:    q.Get("q"),
		})
		if err != nil {
			WriteError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"data": res.Records,
			"meta": map[string]any{
				"total": len(res.Records),
				"zone":  res.Zone,
			},
		})
	})

	register("POST", base, func(w http.ResponseWriter, r *http.Request) {
		var in dns.CreateInput
		if !decodeDNSBody(w, r, &in, "type name content ttl proxied priority data comment") {
			return
		}
		rec, err := s.CreateRecord(r.Context(), r.PathValue("id"), r.PathValue("zone_id"), in)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, http.StatusCreated, rec)
	})

	register("PATCH", base+"/{record_id}", func(w http.ResponseWriter, r *http.Request) {
		var in dns.PatchInput
		if !decodeDNSBody(w, r, &in, "type name content ttl proxied priority data comment expected_modified_on") {
			return
		}
		rec, err := s.PatchRecord(r.Context(), r.PathValue("id"), r.PathValue("zone_id"), r.PathValue("record_id"), in)
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, http.StatusOK, rec)
	})

	register("DELETE", base+"/{record_id}", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		for k, v := range q {
			if len(v) != 1 || k != "expected_modified_on" {
				WriteError(w, invalidParameter("query"))
				return
			}
		}
		if r.ContentLength != 0 {
			WriteError(w, invalidParameter("body"))
			return
		}
		err := s.DeleteRecord(r.Context(), r.PathValue("id"), r.PathValue("zone_id"), r.PathValue("record_id"), q.Get("expected_modified_on"))
		if err != nil {
			WriteError(w, err)
			return
		}
		WriteData(w, http.StatusOK, map[string]bool{"deleted": true})
	})
}

func decodeDNSBody(w http.ResponseWriter, r *http.Request, dst any, fields string) bool {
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
