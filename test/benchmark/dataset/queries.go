package dataset

import (
	"bytes"
	"fmt"
)

// Each file contains FQDNs only. The first six scenarios use A queries;
// the remaining files use the type in the filename.
func queryLists(zones []zone) map[string]*bytes.Buffer {
	lists := make(map[string]*bytes.Buffer)
	for _, name := range []string{
		"direct", "cname", "multi", "nxdomain", "nodata", "wildcard",
		"aaaa", "txt", "mx", "ns", "soa",
	} {
		lists[name] = new(bytes.Buffer)
	}
	var roots, backups []zone
	for _, z := range zones {
		if z.name == z.root {
			roots = append(roots, z)
		} else {
			backups = append(backups, z)
		}
	}
	// Each batch visits three roots and seven backups in both modes.
	// Spread small samples across the pool; on later passes vary the owner.
	sample := func(batches int, add func(zone, int)) {
		for batch := range batches {
			for j := range 10 {
				pool, n, total := roots, batch*3+j, batches*3
				if j >= 3 {
					pool, n, total = backups, batch*7+j-3, batches*7
				}
				if total < len(pool) {
					n = n * len(pool) / total
				}
				add(pool[n%len(pool)], n/len(pool))
			}
		}
	}
	// Only one apex and one AAAA owner per zone.
	sample(len(roots)/3, func(z zone, _ int) {
		for _, name := range []string{"txt", "mx", "ns", "soa"} {
			fmt.Fprintln(lists[name], z.name+".")
		}
		fmt.Fprintln(lists["aaaa"], "ipv6."+z.name+".")
		fmt.Fprintln(lists["nodata"], "ipv6."+z.name+".")
	})
	sample(len(roots), func(z zone, i int) {
		owner := "probe"
		if i > 0 {
			owner = fmt.Sprintf("a%d", i-1)
		}
		fmt.Fprintf(lists["direct"], "%s.%s.\n", owner, z.name)
	})
	// Keep the larger pools bounded at 100,000 names per scenario.
	sample(min(30*len(roots), 10000), func(z zone, i int) {
		single, multi := "single", "multi"
		if i > 0 {
			s := z.suffix(i - 1)
			single, multi = "c"+s, "m"+s
			if i%2 == 0 {
				multi = "long-chain-" + s
			}
		}
		fmt.Fprintf(lists["cname"], "%s.%s.\n", single, z.name)
		fmt.Fprintf(lists["multi"], "%s.%s.\n", multi, z.name)
		fmt.Fprintf(lists["wildcard"], "host%d.wild.%s.\n", i, z.name)
		fmt.Fprintf(lists["nxdomain"], "missing%d.%s.\n", i, z.name)
	})
	return lists
}
