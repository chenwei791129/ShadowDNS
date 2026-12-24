package prunebackup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ZoneFile is the main file of one zone declaration.
type ZoneFile struct {
	Path   string
	Backup bool
}

// FileUses records which kinds of zones read each file, so that pruning one
// backup zone does not take records away from another zone. Keys are paths with
// symlinks resolved.
type FileUses map[string]fileUse

type fileUse struct {
	zones     int  // zone declarations that read the file
	nonBackup bool // at least one of them is not a backup zone
}

// IndexFileUses follows the $INCLUDE directives of every zone declared in
// named.conf. A file that does not exist is skipped: no server can be reading it.
func IndexFileUses(zones []ZoneFile) (FileUses, error) {
	uses := FileUses{}
	// Relative $INCLUDE paths depend on the path a file was reached by, so these
	// are keyed by unresolved path.
	includes := map[string][]string{} // direct includes of each file
	resolved := map[string]string{}

	for _, z := range zones {
		counted := map[string]bool{} // by resolved path: a zone counts once per file
		seen := map[string]bool{z.Path: true}
		for queue := []string{z.Path}; len(queue) > 0; {
			path := queue[0]
			queue = queue[1:]
			if _, ok := includes[path]; !ok {
				targets, err := scanIncludes(path)
				if err != nil {
					return nil, err
				}
				includes[path], resolved[path] = targets, resolvePath(path)
			}
			if key := resolved[path]; !counted[key] {
				counted[key] = true
				u := uses[key]
				u.zones++
				u.nonBackup = u.nonBackup || !z.Backup
				uses[key] = u
			}
			for _, t := range includes[path] {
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
func scanIncludes(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("prunebackup: read %q: %w", path, err)
	}
	var targets []string
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "$") {
			continue
		}
		name, target := parseDirective(line)
		if !strings.EqualFold(name, directiveInclude) || target == "" {
			continue
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(filepath.Dir(path), target)
		}
		// The zone parser cleans include paths before it opens them.
		targets = append(targets, filepath.Clean(target))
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
