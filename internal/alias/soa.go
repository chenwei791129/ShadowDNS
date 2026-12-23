package alias

import "codeberg.org/miekg/dns"

// BackupSOA constructs the SOA record to return for a backup zone's apex.
// It copies all numeric fields from rootSOA verbatim, sets the owner Name to
// backup origin, and rewrites MNAME (Ns) + RNAME (Mbox) via the in-bailiwick rule.
//
// rootSOA MUST not be nil; pass the rootZone.SOA pointer.
//
// Returns a fresh *dns.SOA (does not mutate rootSOA).
func BackupSOA(rootSOA *dns.SOA, root, backup string) *dns.SOA {
	soa := *rootSOA
	soa.Hdr.Name = backup
	soa.Ns = RewriteName(rootSOA.Ns, root, backup)
	soa.Mbox = RewriteName(rootSOA.Mbox, root, backup)
	return &soa
}
