package talk

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// version says which node agent a machine runs, compared with the one the gateway hands out.
type version struct {
	At    int64  `json:"at,omitempty"`    // when it was built, in seconds; 0 if it does not say
	State string `json:"state,omitempty"` // "same" | "old" | "other"; "" when there is nothing to compare with
}

// buildRe is what agent/build.rs makes: when it was built, and a hash of its source.
var buildRe = regexp.MustCompile(`^([0-9]{10})-([0-9a-f]{16})$`)

func parseBuild(s string) (at int64, source string) {
	m := buildRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, ""
	}
	at, _ = strconv.ParseInt(m[1], 10, 64)
	return at, m[2]
}

// givenBuild is written by deploy/setup/build.ps1. It is read each time: it changes without a restart.
func (s *Service) givenBuild() string {
	b, err := os.ReadFile(filepath.Join(s.cfg.Setup, "version.txt"))
	if err != nil {
		return ""
	}
	return string(b)
}

func compare(runs, given string) *version {
	at, source := parseBuild(runs)
	givenAt, givenSource := parseBuild(given)
	v := &version{At: at}
	switch {
	case givenSource == "":
	case source == givenSource:
		v.State = "same"
	case at < givenAt:
		v.State = "old"
	default:
		v.State = "other"
	}
	return v
}
