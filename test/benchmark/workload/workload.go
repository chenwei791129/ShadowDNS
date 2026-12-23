// Package workload prepares repeatable dnspyre query files from a private dataset.
package workload

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/chenwei791129/ShadowDNS/test/benchmark/dataset"
)

type scenarioWeight struct {
	name  string
	slots int
}

// Each worker starts at the first name, so balance even short runs in blocks of 20.
var mixed = []scenarioWeight{
	{"direct", 6}, {"cname", 7}, {"multi", 3}, {"nxdomain", 2}, {"nodata", 1}, {"wildcard", 1},
}

// Prepare writes a derived list alongside (not over) the dataset inputs. The
// caller owns dir and removes it after all workers have finished with the file.
func Prepare(dir string, m dataset.Manifest, scenario, distribution string) (path, qtype string, err error) {
	if distribution != "uniform" && distribution != "hotspot" {
		return "", "", fmt.Errorf("unknown distribution %q", distribution)
	}
	specs := []scenarioWeight{{scenario, 1}}
	qtype = "A"
	switch scenario {
	case "mixed":
		specs = mixed
	case "direct", "cname", "multi", "nxdomain", "nodata", "wildcard":
	case "aaaa", "txt", "mx", "ns", "soa":
		qtype = strings.ToUpper(scenario)
	default:
		return "", "", fmt.Errorf("unknown scenario %q", scenario)
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		return "", "", err
	}
	var order []int
	lists := make([][]string, len(specs))
	var rounds int
	for i, spec := range specs {
		data, err := os.ReadFile(filepath.Join(dir, "queries", spec.name+".txt"))
		if err != nil {
			return "", "", err
		}
		names := strings.Fields(string(data))
		if len(names) == 0 || len(names)%10 != 0 {
			return "", "", fmt.Errorf("incomplete %s query batches", spec.name)
		}
		if i == 0 {
			rounds = len(names)
			if scenario == "mixed" {
				// Direct is the limiting pool. Ten rounds give even the 5% scenarios
				// a full 3:7 batch; Tiny cycles its 30 direct names twice.
				rounds = 10 * max(1, len(names)/(10*spec.slots))
			}
		}
		// Independent streams keep the selected names identical across distributions.
		rng := rand.New(rand.NewPCG(uint64(m.Seed), uint64(i+1)))
		lists[i] = sequence(rng, names, rounds*spec.slots, distribution == "hotspot")
		for range spec.slots {
			order = append(order, i)
		}
	}
	rng := rand.New(rand.NewPCG(uint64(m.Seed), 0))
	var out bytes.Buffer
	for len(lists[0]) > 0 {
		rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		for _, i := range order {
			out.WriteString(lists[i][0])
			out.WriteByte('\n')
			lists[i] = lists[i][1:]
		}
	}
	path = filepath.Join(dir, "workload-"+scenario+"-"+distribution+".txt")
	if err := os.WriteFile(path, out.Bytes(), 0o600); err != nil {
		return "", "", err
	}
	return path, qtype, nil
}

func sequence(rng *rand.Rand, names []string, count int, hotspot bool) []string {
	// dataset v1 stores three roots then seven backups in both modes, even
	// though standalone's manifest counts every zone as a root.
	var roots, backups []string
	for batch := range slices.Chunk(names, 10) {
		roots = append(roots, batch[:3]...)
		backups = append(backups, batch[3:]...)
	}
	roots = sample(rng, roots, count/10*3, hotspot)
	backups = sample(rng, backups, count/10*7, hotspot)
	out := make([]string, 0, len(roots)+len(backups))
	for rootBatch := range slices.Chunk(roots, 3) {
		out = append(out, rootBatch...)
		out = append(out, backups[:7]...)
		backups = backups[7:]
		batch := out[len(out)-10:]
		rng.Shuffle(10, func(i, j int) { batch[i], batch[j] = batch[j], batch[i] })
	}
	return out
}

func sample(rng *rand.Rand, names []string, count int, hotspot bool) []string {
	rng.Shuffle(len(names), func(i, j int) { names[i], names[j] = names[j], names[i] })
	names = names[:min(count, len(names))]
	if !hotspot {
		out := make([]string, count)
		for i := range out {
			out[i] = names[i%len(names)]
		}
		return out
	}
	// Round 20% separately in each pool (one hot root and one hot backup
	// for a 3:7 batch). Five draws per slot keep the traffic split exact.
	n := (len(names) + 2) / 5
	hot, cold := names[:n], names[n:]
	out := make([]string, 0, 5*count)
	for i := range count {
		for j := range 4 {
			out = append(out, hot[(4*i+j)%len(hot)])
		}
		out = append(out, cold[i%len(cold)])
	}
	return out
}
