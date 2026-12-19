package tunnel_server

import (
	"log"
	"strings"
	"sync"
	"time"

	"redock/api_gateway"
	"redock/cloudflare"
)

// tunnelRecordComment marks the A records the tunnel server creates
// (CreateTunnelDNSRecord). Only records carrying it are ever swept.
const tunnelRecordComment = "tunnel"

const (
	dnsSweepInterval = time.Hour
	// A record must look orphaned in two sweeps at least this far apart
	// before it is deleted. This covers a domain being created (the record
	// exists a moment before the domain stores its ID) and a database that
	// is briefly empty or still loading.
	dnsSweepGrace = 30 * time.Minute
)

// Cloudflare calls, replaceable in tests.
var (
	listZoneRecords = func(zoneID string) ([]*cloudflare.CloudflareDNSRecord, error) {
		mgr := cloudflare.GetCloudflareManager()
		if mgr == nil {
			return nil, errCloudflareUnavailable
		}
		return mgr.ListDNSRecords(zoneID)
	}
	deleteZoneRecord = DeleteTunnelDNSRecord
	// gatewayHosts lists the hosts the API gateway serves. A record for one of
	// them is never swept, even if it carries the tunnel comment: it may be the
	// panel's own address.
	gatewayHosts = func() []string {
		g := api_gateway.GetGateway()
		if g == nil {
			return nil
		}
		cfg := g.GetConfigCopy()
		if cfg == nil {
			return nil
		}
		var hosts []string
		for _, r := range cfg.Routes {
			hosts = append(hosts, r.Hosts...)
		}
		return hosts
	}
)

type sweepError string

func (e sweepError) Error() string { return string(e) }

const errCloudflareUnavailable = sweepError("cloudflare manager not initialized")

var (
	orphanMu   sync.Mutex
	orphanSeen = map[string]time.Time{} // record ID -> first sweep that found it orphaned
)

// SweepOrphanDNSRecords deletes tunnel A records in the tunnel zone that no
// tunnel domain owns any more: left behind when a delete reached Cloudflare
// while it was failing. Such a record would keep pointing at this server's
// IP, and at someone else's if that IP ever changes hands.
//
// A record is only touched when it carries the tunnel comment, sits under the
// tunnel domain suffix, matches no domain by record ID or by name, is not a
// host the API gateway serves, and was
// already orphaned in an earlier sweep at least dnsSweepGrace ago.
func SweepOrphanDNSRecords() {
	cfg := GetConfig()
	if cfg == nil || cfg.CloudflareZoneID == "" || cfg.DomainSuffix == "" {
		return
	}
	records, err := listZoneRecords(cfg.CloudflareZoneID)
	if err != nil {
		log.Printf("tunnel_server: DNS sweep: list records: %v", err)
		return
	}

	ownedIDs := map[string]bool{}
	ownedNames := map[string]bool{}
	for _, d := range AllDomains() {
		if d.CloudflareRecordID != "" {
			ownedIDs[d.CloudflareRecordID] = true
		}
		ownedNames[strings.ToLower(d.FullDomain)] = true
	}
	for _, h := range gatewayHosts() {
		ownedNames[strings.ToLower(strings.TrimSpace(h))] = true
	}
	suffix := "." + strings.ToLower(strings.TrimPrefix(cfg.DomainSuffix, "."))

	now := time.Now()
	stillOrphan := map[string]bool{}
	orphanMu.Lock()
	defer orphanMu.Unlock()
	for _, r := range records {
		name := strings.ToLower(strings.TrimSuffix(r.Name, "."))
		if r.Type != "A" || r.Comment != tunnelRecordComment || !strings.HasSuffix(name, suffix) {
			continue
		}
		if ownedIDs[r.RecordID] || ownedNames[name] {
			continue
		}
		stillOrphan[r.RecordID] = true
		first, seen := orphanSeen[r.RecordID]
		if !seen {
			orphanSeen[r.RecordID] = now
			continue
		}
		if now.Sub(first) < dnsSweepGrace {
			continue
		}
		if err := deleteZoneRecord(cfg.CloudflareZoneID, r.RecordID); err != nil {
			log.Printf("tunnel_server: DNS sweep: delete orphan record %s: %v", name, err)
			continue
		}
		delete(orphanSeen, r.RecordID)
		delete(stillOrphan, r.RecordID)
		notifyTunnelEvent("tunnel-dns-orphan-"+r.RecordID, "Orphan tunnel DNS record removed",
			"The A record "+name+" pointed at "+r.Content+" but no tunnel domain owned it; it was deleted.")
	}
	// Forget records that were claimed or deleted meanwhile.
	for id := range orphanSeen {
		if !stillOrphan[id] {
			delete(orphanSeen, id)
		}
	}
}

// RunDNSSweepLoop runs SweepOrphanDNSRecords every dnsSweepInterval. Call from a goroutine.
func RunDNSSweepLoop() {
	time.Sleep(2 * time.Minute)
	SweepOrphanDNSRecords()
	ticker := time.NewTicker(dnsSweepInterval)
	defer ticker.Stop()
	for range ticker.C {
		SweepOrphanDNSRecords()
	}
}
