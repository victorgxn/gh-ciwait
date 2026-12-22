package analyze

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

// GitHub's list prices in dollars a minute, from docs.github.com (Actions runner pricing), read in December 2026.
// Every job is rounded up to a whole minute. Standard runners are free for public repositories.
const PricesRead = "December 2026"

var (
	standard = regexp.MustCompile(`^(ubuntu-slim|(?:ubuntu|windows|macos)-(?:latest|[\d.]+)(?:-(?:arm|vs\d+|intel))?)$`)
	bigMac   = regexp.MustCompile(`^macos-[\w.]+-(large|xlarge)$`)
	cores    = regexp.MustCompile(`(?:^|\D)(\d+)[-_ ]?(?:v?cpus?|cores?)\b`)
	rented   = regexp.MustCompile(`blacksmith|depot|buildjet|namespace|nscloud|warp|ubicloud|runs-on|cirrus|codebuild|circleci|actuated|garnix|latchkey`)

	arm = regexp.MustCompile(`(?:^|[^a-z])(?:arm(?:64)?|aarch64)(?:$|[^a-z0-9])`)

	// by system and processor, then by cores
	larger = map[string]map[int]float64{
		"linux":       {2: .006, 4: .012, 8: .022, 16: .042, 32: .082, 64: .162, 96: .252},
		"linux arm":   {2: .005, 4: .008, 8: .014, 16: .026, 32: .050, 64: .098},
		"linux gpu":   {4: .052},
		"windows":     {4: .022, 8: .042, 16: .082, 32: .162, 64: .322, 96: .552},
		"windows arm": {2: .008, 4: .014, 8: .026, 16: .050, 32: .098, 64: .194},
		"windows gpu": {4: .102},
	}
)

// Prices tells what a minute on a runner costs.
type Prices struct {
	Public bool
	Own    map[string]float64 // set by the user, by label; these win
}

// Minute returns the price of a minute on a runner with these labels. ok is false when nobody but the bill knows.
func (p Prices) Minute(labels []string) (usd float64, ok bool) {
	for _, l := range labels {
		if v, set := p.Own[strings.ToLower(l)]; set {
			return v, true
		}
	}
	for _, l := range labels {
		switch l = strings.ToLower(l); {
		case l == "self-hosted":
			return 0, false
		case standard.MatchString(l):
			switch {
			case p.Public:
				return 0, true
			case l == "ubuntu-slim":
				return .002, true
			case strings.HasPrefix(l, "macos"):
				return .062, true
			case strings.HasPrefix(l, "windows"):
				return .010, true
			case strings.HasSuffix(l, "-arm"):
				return .005, true
			}
			return .006, true
		case bigMac.MatchString(l):
			if strings.HasSuffix(l, "-xlarge") {
				return .102, true
			}
			return .077, true
		}
	}
	for _, l := range labels { // larger runners have names their owners choose; many say their size
		l = strings.ToLower(l)
		m := cores.FindStringSubmatch(l)
		if m == nil || rented.MatchString(l) {
			continue
		}
		kind := ""
		switch {
		case strings.Contains(l, "windows"):
			kind = "windows"
		case strings.Contains(l, "ubuntu"), strings.Contains(l, "linux"):
			kind = "linux"
		}
		switch {
		case strings.Contains(l, "gpu"):
			kind += " gpu"
		case arm.MatchString(l):
			kind += " arm"
		}
		n, _ := strconv.Atoi(m[1])
		if v, known := larger[kind][n]; known {
			return v, true
		}
	}
	return 0, false
}

// hosted reports whether GitHub's standard runners take the job, so the plan's limit on jobs at once applies.
func hosted(labels []string) bool {
	return len(labels) == 1 && standard.MatchString(strings.ToLower(labels[0]))
}

// billed is what GitHub counts for a job: whole minutes, rounded up.
func billed(seconds float64) float64 { return math.Ceil(seconds / 60) }
