package analyze

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Dur writes seconds the way people say them: 45s, 3m 20s, 2h 05m.
func Dur(s float64) string {
	n := int(math.Round(math.Abs(s)))
	switch {
	case n < 60:
		return fmt.Sprintf("%ds", n)
	case n < 3600:
		return fmt.Sprintf("%dm %02ds", n/60, n%60)
	}
	n = (n + 30) / 60
	return fmt.Sprintf("%dh %02dm", n/60, n%60)
}

// Long writes a large amount of time, such as a week's waiting, without seconds nobody needs.
func Long(s float64) string {
	switch h := s / 3600; {
	case h >= 10:
		return fmt.Sprintf("%.0f hours", h)
	case h >= 1.95:
		return fmt.Sprintf("%.1f hours", h)
	case s >= 90:
		return fmt.Sprintf("%.0f minutes", s/60)
	}
	return Dur(s)
}

// Percent writes a share as a whole percentage, without calling a rare thing 0% or a common one 100%.
func Percent(share float64) string {
	switch p := share * 100; {
	case p <= 0:
		return "0%"
	case p < 1:
		return "<1%"
	case p > 99 && p < 100:
		return "99%"
	default:
		return fmt.Sprintf("%.0f%%", p)
	}
}

// code marks a name taken from the repository. Reports print it as code, and strip what could break out of it.
func code(name string) string { return "`" + strings.ReplaceAll(name, "`", "'") + "`" }

// list joins names as code: `a`, `b` and `c`; past most it counts the rest.
func list(names []string, most int) string {
	var out []string
	for i, n := range names {
		if i == most && len(names) > most+1 {
			out = append(out, fmt.Sprintf("%d more", len(names)-most))
			break
		}
		out = append(out, code(n))
	}
	return and(out)
}

// and joins words: a, b and c.
func and(s []string) string {
	if len(s) < 2 {
		return strings.Join(s, "")
	}
	return strings.Join(s[:len(s)-1], ", ") + " and " + s[len(s)-1]
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

var bareWord = regexp.MustCompile(`^[A-Za-z_][\w./-]*$`)

// plainYAML writes a name so that YAML reads it as text: a branch called 1.10 isn't the number 1.1.
func plainYAML(s string) string {
	if bareWord.MatchString(s) {
		return s
	}
	return strconv.Quote(s)
}
