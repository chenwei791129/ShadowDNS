package dataset

import (
	"bytes"
	"fmt"
	"math/rand/v2"
)

type zone struct {
	name, root string
	count      int
	salt       uint64
}

func (p scale) layout(seed int64) []zone {
	// Each 100-zone block has seven alias groups and six independent
	// roots. Size multipliers balance across members, not just roots.
	type group struct{ members, percent int }
	groups := []group{
		{40, 100}, {24, 75}, {12, 150}, {8, 100}, {5, 100}, {3, 100}, {2, 100},
		{1, 50}, {1, 150}, {1, 75}, {1, 125}, {1, 100}, {1, 100},
	}
	if p.zones == 10 {
		groups = []group{{2, 200}, {3, 100}, {5, 60}}
	}
	rng := rand.New(rand.NewPCG(uint64(seed), 1))
	zones := make([]zone, 0, p.zones)
	for len(zones) < p.zones {
		for _, g := range groups {
			root := fmt.Sprintf("z%04d.example.test", len(zones))
			salt := rng.Uint64()
			for range g.members {
				name := fmt.Sprintf("z%04d.example.test", len(zones))
				zones = append(zones, zone{name, root, p.averageRR * g.percent / 100, salt})
			}
		}
	}
	return zones
}

func (z zone) suffix(i int) string {
	if i%2 == 0 {
		return fmt.Sprintf("%d", i)
	}
	return fmt.Sprintf("%d.edge-%016x", i, z.salt)
}

func (z zone) records(v View, mode string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "$TTL 300\n@ IN TXT %q\n", z.name)
	if mode == "alias" && z.name != z.root {
		return b.Bytes()
	}
	// Relative names let the same records serve standalone and rewritten zones.
	fmt.Fprintf(&b, `@ IN SOA ns hostmaster 1 3600 600 86400 60
@ IN NS ns
ns IN A 198.51.100.1
@ IN MX 10 ns
probe IN A %s
single IN CNAME probe
multi IN CNAME single
*.wild IN A 198.51.100.2
ipv6 IN AAAA 2001:db8::1
`, v.ProbeA)
	// About 1.3% A, including ns, probe and the wildcard. Many CNAMEs
	// share each remaining address; only probe changes between views.
	targets := z.count/75 - 3
	for i := range targets {
		fmt.Fprintf(&b, "a%d IN A 203.0.113.%d\n", i, i+1)
	}
	// After the ten fixed records and A targets, fill with chains of up
	// to three hops. A partial final chain still ends at a valid A.
	for i := range z.count - 10 - targets {
		n := i / 3
		s := z.suffix(n)
		switch i % 3 {
		case 0:
			fmt.Fprintf(&b, "c%s IN CNAME a%d\n", s, n%targets)
		case 1:
			fmt.Fprintf(&b, "m%s IN CNAME c%s\n", s, s)
		case 2:
			fmt.Fprintf(&b, "long-chain-%s IN CNAME m%s\n", s, s)
		}
	}
	return b.Bytes()
}
