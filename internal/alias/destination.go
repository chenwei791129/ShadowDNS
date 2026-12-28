package alias

import (
	"slices"
	"strings"

	"codeberg.org/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
	"github.com/chenwei791129/ShadowDNS/internal/zone"
)

// DiffersFromRoot returns a function that reports whether the backup zone's address
// and CNAME records at owner override the root zone. It compares records at shared
// names but only destinations at backup-only names, so millions of names can share
// a wildcard answer. Keep backupZone intact until all comparisons are done.
//
// origins has the origins of all zones in the view, in lookup-fold form. A more
// specific one answers for the names below it, not the backup zone.
func DiffersFromRoot(backupZone, rootZone *zone.Zone, origins map[string]bool, backupOriginalCase string, rewriteRDATALabels bool) func(owner string) bool {
	if rootZone == nil {
		return nil
	}
	d := &destinations{
		backupZone: backupZone, rootZone: rootZone, origins: origins,
		backupOriginalCase: backupOriginalCase, rewriteRDATALabels: rewriteRDATALabels,
		targets: map[string]string{}, names: map[string]string{}, wildcards: map[string]string{},
	}
	var rootOwner []byte
	return func(owner string) bool {
		if !dnsutil.IsInZone(owner, backupZone.Origin) {
			return false
		}
		// A direct map lookup avoids allocating a string for names missing from the root.
		rootOwner = append(append(rootOwner[:0], strings.TrimSuffix(owner, backupZone.Origin)...), rootZone.Origin...)
		own := backupZone.HostRecords(owner)
		if _, ok := rootZone.Records[string(rootOwner)]; ok {
			if root := rootZone.HostRecords(string(rootOwner)); len(root) > 0 {
				return !SameHosts(own, root, rootZone.Origin, backupOriginalCase, rewriteRDATALabels)
			}
		}
		if d.wildcardHops == nil { // many backup zones never get here
			d.wildcardHops = map[string]bool{}
			d.findWildcardHops(backupZone, true)
			d.findWildcardHops(rootZone, false)
		}
		if len(own) == 1 {
			if cname, ok := own[0].(*dns.CNAME); ok {
				dest, ok := d.targets[cname.Target]
				if !ok {
					dest = d.follow(own, true)
					d.targets[cname.Target] = dest
				}
				return dest != d.withoutHosts(owner) || d.wildcardHops[owner]
			}
		}
		return d.follow(own, true) != d.withoutHosts(owner) || d.wildcardHops[owner]
	}
}

// destinations finds where names of a backup zone lead: to a set of addresses, to a
// name outside the zone, or nowhere (""). It reads the complete backup zone. That gives
// the same results as the server, which loads only the records that differ, because a
// record that is not loaded leads to the same destination as what replaces it: a
// wildcard, whose CNAME chain passes only through names that are loaded.
type destinations struct {
	backupZone, rootZone *zone.Zone
	origins              map[string]bool
	backupOriginalCase   string
	rewriteRDATALabels   bool

	// Most names share a few CNAME targets and parents.
	targets   map[string]string // by CNAME target as written in the backup zone
	names     map[string]string // by CNAME target in lookup-fold form
	wildcards map[string]string // by parent

	// Keep backup-only names and wildcards on a wildcard's CNAME chain so the
	// wildcard cannot replace a name it depends on.
	wildcardHops map[string]bool
}

func (d *destinations) findWildcardHops(z *zone.Zone, own bool) {
	for _, owner := range z.Wildcards() {
		d.addHops(z.HostRecords(owner), own)
	}
}

func (d *destinations) addHops(rrs []dns.RR, own bool) {
	for seen := map[string]bool{}; ; {
		name, inZone := d.target(rrs, own)
		if !inZone || seen[name] {
			return
		}
		seen[name] = true
		rrs, own = d.hostRecords(name)
		if own {
			d.wildcardHops[name] = true // no effect on names that both zones have
		}
		if len(rrs) == 0 {
			// Another wildcard answers. Its own chain is searched separately.
			if owner, _, fromBackup := d.wildcardFor(name); fromBackup {
				d.wildcardHops[owner] = true
			}
			return
		}
	}
}

const cnameLoop = "loop"

// resolve follows an in-zone CNAME target in lookup-fold form.
func (d *destinations) resolve(name string) string {
	if dest, ok := d.names[name]; ok {
		return dest
	}
	d.names[name] = cnameLoop // until the result is known
	var dest string
	if rrs, own := d.hostRecords(name); len(rrs) > 0 {
		dest = d.follow(rrs, own)
	} else {
		dest = d.withoutHosts(name)
	}
	d.names[name] = dest
	return dest
}

// hostRecords returns the host records at name that answer for the backup zone. If
// both zones have equal ones, those are the root's: with rewrite_rdata_labels, equal
// CNAMEs can lead to different names.
func (d *destinations) hostRecords(name string) (rrs []dns.RR, own bool) {
	rrs = d.backupZone.HostRecords(name)
	root := d.rootZone.HostRecords(d.rootName(name))
	if len(rrs) == 0 || len(root) > 0 && SameHosts(rrs, root, d.rootZone.Origin, d.backupOriginalCase, d.rewriteRDATALabels) {
		return root, false
	}
	return rrs, true
}

// follow returns where the host records of one name lead. own tells that they come
// from the backup zone.
func (d *destinations) follow(rrs []dns.RR, own bool) string {
	var addrs []string
	for _, rr := range rrs {
		switch rr := rr.(type) {
		case *dns.A:
			addrs = append(addrs, rr.Addr.String())
		case *dns.AAAA:
			addrs = append(addrs, rr.Addr.String())
		}
	}
	target, inZone := d.target(rrs, own)
	if len(addrs) > 0 {
		slices.Sort(addrs)
		dest := strings.Join(addrs, " ")
		if target != "" {
			// The CNAME answers for the other address family. Not worth resolving:
			// this never equals plain addresses, so the records are loaded.
			dest += " CNAME " + target
		}
		return dest
	}
	switch {
	case target == "":
		return ""
	case inZone:
		return d.resolve(target)
	}
	return "CNAME " + target
}

// target returns the target of the last CNAME in rrs, the one that queries follow, or
// "". It is a name of the backup zone in lookup-fold form. inZone tells that this zone
// answers for it.
func (d *destinations) target(rrs []dns.RR, own bool) (name string, inZone bool) {
	for _, rr := range slices.Backward(rrs) {
		cname, ok := rr.(*dns.CNAME)
		if !ok {
			continue
		}
		name = cname.Target
		if !own {
			// rewrite_rdata_labels changes what is answered, not where a chain goes
			// within the root zone.
			rewrite := RewriteName
			if d.rewriteRDATALabels && !dnsutil.IsInZone(dnsutil.LookupKey(name), d.rootZone.Origin) {
				rewrite = RewriteNameAnywhere
			}
			name = rewrite(name, d.rootZone.Origin, d.backupOriginalCase)
		}
		name = dnsutil.LookupKey(name)
		return name, dnsutil.IsInZone(name, d.backupZone.Origin) && !d.inChildZone(name)
	}
	return "", false
}

// withoutHosts returns where name leads if it has no host records of its own.
func (d *destinations) withoutHosts(name string) string {
	off, end := dnsutil.NextLabel(name, 0)
	if end {
		return ""
	}
	parent := name[off:]
	if name[:off] == "*." {
		// Not the same as for other names below parent, which this wildcard covers.
		_, rrs, own := d.wildcardFor(name)
		return d.follow(rrs, own)
	}
	if dest, ok := d.wildcards[parent]; ok {
		return dest
	}
	d.wildcards[parent] = cnameLoop // until the result is known
	_, rrs, own := d.wildcardFor(name)
	dest := d.follow(rrs, own)
	d.wildcards[parent] = dest
	return dest
}

// wildcardFor returns the wildcard that answers for name if name has no host records
// of its own, and the wildcard's host records, if any. own tells that they come from
// the backup zone. The search follows zone.LookupWildcardOverlay.
func (d *destinations) wildcardFor(name string) (owner string, rrs []dns.RR, own bool) {
	for parent := name; parent != d.backupZone.Origin; {
		off, end := dnsutil.NextLabel(parent, 0)
		if end {
			break
		}
		parent = parent[off:]
		owner = "*." + parent
		if owner != name {
			if rrs, own = d.hostRecords(owner); len(rrs) > 0 {
				return owner, rrs, own
			}
		}
		if d.otherRecordsAt(owner) {
			return owner, nil, false
		}
		if _, ok := d.rootZone.Records[d.rootName(parent)]; ok {
			break
		}
	}
	return "", nil, false
}

// otherRecordsAt reports whether a wildcard without host records exists, which ends
// the search.
func (d *destinations) otherRecordsAt(wildcard string) bool {
	if _, ok := d.rootZone.Records[d.rootName(wildcard)]; ok {
		return true
	}
	found := false
	d.backupZone.Records[wildcard].Each(func(qtype uint16, _ []dns.RR) {
		found = found || dnsutil.Overridable(wildcard, qtype)
	})
	return found
}

func (d *destinations) inChildZone(name string) bool {
	for name != d.backupZone.Origin {
		if d.origins[name] {
			return true
		}
		off, end := dnsutil.NextLabel(name, 0)
		if end {
			break
		}
		name = name[off:]
	}
	return false
}

func (d *destinations) rootName(name string) string {
	return RewriteQName(name, d.backupZone.Origin, d.rootZone.Origin)
}
