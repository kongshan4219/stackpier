//go:build !webui

package webui

import "net/http"

// Handler preserves the API-only server in builds without an embedded UI.
func Handler(api http.Handler) http.Handler { return api }
