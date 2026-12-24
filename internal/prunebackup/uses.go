package prunebackup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"codeberg.org/miekg/dns"

	"github.com/chenwei791129/ShadowDNS/internal/dnsutil"
)

// ZoneFile is the main file of one zone declaration.
type ZoneFile struct {
	Path   string
	Origin string
	Backup bool
}

// FileUses records which kinds of zones read each file, so that pruning one
// backup zone does not take records away from another zone. Keys are paths with
// symlinks resolved.
type FileUses map[string]fileUse

type fileUse struct {
	zones     int  // zone declarations that read the file; one that reads it twice counts twice
	nonBackup bool // at least one of them is not a backup zone

	// underscore tells that a zone reads the file below an origin with a label
	// that starts with "_". Every CNAME in it is an override there.
	underscore bool
}

// include is a file together with the kind of origin it is read below.
type include struct {
	path       string
	underscore bool
	again      bool // the zone has read the file before, maybe below another origin
}

// IndexFileUses follows the $INCLUDE directives of every zone declared in
// named.conf. A file that does not exist is skipped: no server can be reading it.
func IndexFileUses(zones []ZoneFile) (FileUses, error) {
	uses := FileUses{}
	// Relative $INCLUDE paths depend on the path a file was reached by, so these
	// are keyed by unresolved path.
	includes := map[string][]include{} // direct includes of each file
	resolved := map[string]string{}

	for _, z := range zones {
		counted := map[include]bool{} // by resolved path and again
		start := include{path: z.Path, underscore: dnsutil.Overridable(z.Origin, dns.TypeCNAME)}
		seen := map[include]bool{start: true}
		read := map[string]bool{resolvePath(z.Path): true}
		for queue := []include{start}; len(queue) > 0; {
			f := queue[0]
			queue = queue[1:]
			if _, ok := includes[f.path]; !ok {
				targets, err := scanIncludes(f.path)
				if err != nil {
					return nil, err
				}
				includes[f.path], resolved[f.path] = targets, resolvePath(f.path)
			}
			key := resolved[f.path]
			u := uses[key]
			if c := (include{path: key, again: f.again}); !counted[c] {
				counted[c] = true
				u.zones++
			}
			u.nonBackup = u.nonBackup || !z.Backup
			u.underscore = u.underscore || f.underscore
			uses[key] = u
			for _, t := range includes[f.path] {
				t.underscore = t.underscore || f.underscore
				target := resolvePath(t.path)
				t.again = f.again || read[target]
				read[target] = true
				if !seen[t] {
					seen[t] = true
					queue = append(queue, t)
				}
			}
		}
	}
	return uses, nil
}

// scanIncludes returns the files path includes directly. It does not parse
// records, because it runs on every zone file, not only on those being pruned.
func scanIncludes(path string) ([]include, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("prunebackup: read %q: %w", path, err)
	}
	var targets []include
	underscore := false // whether any $ORIGIN so far has such a label
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "$") {
			continue
		}
		name, target := parseDirective(line)
		switch {
		case strings.EqualFold(name, directiveOrigin):
			underscore = underscore || dnsutil.Overridable(target, dns.TypeCNAME)
			continue
		case !strings.EqualFold(name, directiveInclude) || target == "":
			continue
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		// The zone parser cleans include paths before it opens them.
		targets = append(targets, include{
			path:       filepath.Clean(target),
			underscore: underscore || dnsutil.Overridable(includeOriginArg(line), dns.TypeCNAME),
		})
	}
	return targets, nil
}

// resolvePath returns path in the form used as FileUses key. Symlinks are resolved
// before cleaning, because cleaning "link/../file" first would name another file.
func resolvePath(path string) string {
	if !filepath.IsAbs(path) {
		if wd, err := os.Getwd(); err == nil {
			path = wd + string(filepath.Separator) + path
		}
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}
