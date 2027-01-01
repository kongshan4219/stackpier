package api

import (
	"testing"
	"time"
)

func TestNativeDownloadTicketExpiresAndIsSingleUse(t *testing.T) {
	tickets := &nativeDownloadTickets{grants: map[string]nativeDownloadGrant{}}
	first, err := tickets.add("/api/v1/backup-objects/example/download", []byte(`{"confirm_token":"secret"}`))
	if err != nil {
		t.Fatal(err)
	}
	grant, ok := tickets.consume(first)
	if !ok || grant.path != "/api/v1/backup-objects/example/download" {
		t.Fatal("wrong grant")
	}
	if _, ok := tickets.consume(first); ok {
		t.Fatal("ticket replay accepted")
	}
	expired, err := tickets.add("/api/v1/workload-backups/example/download", nil)
	if err != nil {
		t.Fatal(err)
	}
	g := tickets.grants[expired]
	g.expires = time.Now().Add(-time.Second)
	tickets.grants[expired] = g
	if _, ok := tickets.consume(expired); ok {
		t.Fatal("expired ticket accepted")
	}
}
