package tunnel_server

import (
	"testing"
	"time"

	"redock/cloudflare"
	"redock/platform/memory"
)

func TestSweepOrphanDNSRecords(t *testing.T) {
	setupDB(t)
	cfg := GetConfig()
	cfg.CloudflareZoneID, cfg.DomainSuffix = "zone1", "example.com"
	if err := UpdateConfig(cfg); err != nil {
		t.Fatal(err)
	}
	owned := &TunnelDomain{FullDomain: "kept.example.com", CloudflareRecordID: "rec-owned"}
	if err := memory.Create[*TunnelDomain](GetDB(), TableTunnelDomains, owned); err != nil {
		t.Fatal(err)
	}

	rec := func(id, name, comment string) *cloudflare.CloudflareDNSRecord {
		return &cloudflare.CloudflareDNSRecord{RecordID: id, Type: "A", Name: name, Content: "203.0.113.5", Comment: comment}
	}
	records := []*cloudflare.CloudflareDNSRecord{
		rec("rec-owned", "kept.example.com", "tunnel"),  // owned by ID
		rec("rec-byname", "kept.example.com", "tunnel"), // owned by name (domain being created)
		rec("rec-orphan", "gone.example.com", "tunnel"), // the one to delete
		rec("rec-manual", "manual.example.com", ""),     // not a tunnel record
		rec("rec-panel", "panel.example.com", "tunnel"), // served by the gateway
		rec("rec-other", "gone.other.org", "tunnel"),    // outside the tunnel zone suffix
		{RecordID: "rec-cname", Type: "CNAME", Name: "x.example.com", Comment: "tunnel"},
	}
	var deleted []string
	oldList, oldDel, oldHosts := listZoneRecords, deleteZoneRecord, gatewayHosts
	t.Cleanup(func() {
		listZoneRecords, deleteZoneRecord, gatewayHosts = oldList, oldDel, oldHosts
		orphanSeen = map[string]time.Time{}
	})
	listZoneRecords = func(string) ([]*cloudflare.CloudflareDNSRecord, error) { return records, nil }
	deleteZoneRecord = func(zone, id string) error { deleted = append(deleted, id); return nil }
	gatewayHosts = func() []string { return []string{"Panel.example.com"} }
	orphanSeen = map[string]time.Time{}

	// First sweep only notes the orphan.
	SweepOrphanDNSRecords()
	if len(deleted) != 0 {
		t.Fatalf("first sweep deleted %v", deleted)
	}
	if len(orphanSeen) != 1 {
		t.Fatalf("orphans noted = %v, want only rec-orphan", orphanSeen)
	}
	// Within the grace period: still nothing.
	SweepOrphanDNSRecords()
	if len(deleted) != 0 {
		t.Fatalf("deleted inside grace period: %v", deleted)
	}
	// After the grace period it goes, and nothing else does.
	orphanSeen["rec-orphan"] = time.Now().Add(-dnsSweepGrace - time.Minute)
	SweepOrphanDNSRecords()
	if len(deleted) != 1 || deleted[0] != "rec-orphan" {
		t.Fatalf("deleted = %v, want [rec-orphan]", deleted)
	}
}

// A record that gets claimed between sweeps is forgotten, not deleted.
func TestSweepForgetsClaimedRecords(t *testing.T) {
	setupDB(t)
	cfg := GetConfig()
	cfg.CloudflareZoneID, cfg.DomainSuffix = "zone1", "example.com"
	_ = UpdateConfig(cfg)
	records := []*cloudflare.CloudflareDNSRecord{{RecordID: "r1", Type: "A", Name: "new.example.com", Comment: "tunnel"}}
	var deleted []string
	oldList, oldDel, oldHosts := listZoneRecords, deleteZoneRecord, gatewayHosts
	t.Cleanup(func() {
		listZoneRecords, deleteZoneRecord, gatewayHosts = oldList, oldDel, oldHosts
		orphanSeen = map[string]time.Time{}
	})
	listZoneRecords = func(string) ([]*cloudflare.CloudflareDNSRecord, error) { return records, nil }
	deleteZoneRecord = func(zone, id string) error { deleted = append(deleted, id); return nil }
	gatewayHosts = func() []string { return nil }
	orphanSeen = map[string]time.Time{}

	SweepOrphanDNSRecords()
	_ = memory.Create[*TunnelDomain](GetDB(), TableTunnelDomains, &TunnelDomain{FullDomain: "new.example.com", CloudflareRecordID: "r1"})
	SweepOrphanDNSRecords()
	if len(orphanSeen) != 0 || len(deleted) != 0 {
		t.Fatalf("claimed record: seen=%v deleted=%v", orphanSeen, deleted)
	}
}
