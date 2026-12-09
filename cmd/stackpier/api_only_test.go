//go:build !webui

package main

import (
	"net/http"
	"testing"
)

func testFrontend(t *testing.T, client *http.Client, baseURL string) {
	for _, path := range []string{"/", "/assets/app.js"} {
		status, ct, body := doHTTPRequest(t, client, http.MethodGet, baseURL+path, "")
		assertUnauthorizedResponse(t, status, ct, body)
	}
}
