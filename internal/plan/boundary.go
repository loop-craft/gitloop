package plan

import (
	"github.com/bmatcuk/doublestar/v4"
)

// alwaysDenied is what no task may change, whatever its allowed_paths say. These
// paths hold the plans and config that decide authority and the workflow that
// runs the audit, so changing them takes an ordinary PR with human review.
var alwaysDenied = []string{".gitloop/**", ".github/workflows/**"}

// ChangedFile is one file changed by a task. PreviousPath is set for renames.
type ChangedFile struct {
	Path         string
	PreviousPath string
}

// CheckBoundary returns the distinct paths that fall outside allowed. Both
// Path and PreviousPath are checked. Anything in alwaysDenied violates, whatever
// allowed says.
func CheckBoundary(allowed []string, files []ChangedFile) []string {
	var out []string
	seen := map[string]bool{}
	flag := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, f := range files {
		for _, p := range []string{f.Path, f.PreviousPath} {
			if p != "" && !inBounds(allowed, p) {
				flag(p)
			}
		}
	}
	return out
}

func inBounds(allowed []string, p string) bool {
	for _, d := range alwaysDenied {
		if ok, err := doublestar.Match(d, p); err != nil || ok {
			return false
		}
	}
	for _, a := range allowed {
		if ok, err := doublestar.Match(a, p); err == nil && ok {
			return true
		}
	}
	return false
}
