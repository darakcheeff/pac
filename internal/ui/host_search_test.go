package ui

import (
	"testing"

	"github.com/darakcheeff/pac/internal/storage"
)

func TestHostSearchFilterAndTags(t *testing.T) {
	h1 := storage.Host{
		ID:          "1",
		Name:        "Prod Web 01",
		Host:        "10.0.1.10",
		Username:    "deploy",
		Description: "Primary nginx",
		Tags:        "prod, web, eu-west",
		Protocol:    storage.ProtoSSH,
	}
	h2 := storage.Host{
		ID:       "2",
		Name:     "Win AD",
		Host:     "10.0.2.20",
		Tags:     "prod, windows",
		Protocol: storage.ProtoRDP,
	}

	e1 := BuildHostSearchEntry(h1)
	e2 := BuildHostSearchEntry(h2)

	if !MatchesHostFilter(e1, "nginx 10.0.1", "ssh", "web") {
		t.Fatalf("expected e1 to match multi-token query + proto + tag")
	}
	if MatchesHostFilter(e1, "", "rdp", "all") {
		t.Fatalf("expected e1 not to match rdp protocol filter")
	}
	if !MatchesHostFilter(e2, "", "rdp", "prod") {
		t.Fatalf("expected e2 to match rdp + prod tag")
	}
	if MatchesHostFilter(e2, "", "all", "web") {
		t.Fatalf("expected e2 not to match web tag")
	}
}

func TestApplyBulkPatch(t *testing.T) {
	h := &storage.Host{
		ID:       "1",
		GroupID:  "root",
		Tags:     "prod, web",
		Username: "olduser",
		AutoSFTP: false,
	}

	ApplyBulkPatch(h, BulkHostPatch{
		ApplyTags:     true,
		TagsMode:      "add",
		Tags:          "web, monitoring",
		ApplyUsername: true,
		Username:      "newuser",
		ApplyAutoSFTP: true,
		AutoSFTP:      true,
	})

	if h.Username != "newuser" {
		t.Fatalf("expected username updated to newuser, got %q", h.Username)
	}
	if !h.AutoSFTP {
		t.Fatalf("expected AutoSFTP to be true")
	}
	if h.Tags != "prod, web, monitoring" {
		t.Fatalf("expected deduplicated merged tags, got %q", h.Tags)
	}
	if h.GroupID != "root" {
		t.Fatalf("expected untouched GroupID to remain root, got %q", h.GroupID)
	}
}
