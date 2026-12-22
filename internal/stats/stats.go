// Package stats holds the few statistics the analysis needs, all rank-based: CI times are skewed and full of
// outliers, so means and normal intervals mislead.
package stats

import (
	"math"
	"math/rand/v2"
	"slices"
	"sync"
)

// Median of x; 0 when x is empty.
func Median(x []float64) float64 { return Quantile(x, .5) }

// Quantile returns the q-th quantile of x with linear interpolation; 0 when x is empty.
func Quantile(x []float64, q float64) float64 {
	if len(x) == 0 {
		return 0
	}
	s := slices.Clone(x)
	slices.Sort(s)
	at := q * float64(len(s)-1)
	i := int(at)
	if i+1 >= len(s) {
		return s[len(s)-1]
	}
	return s[i] + (at-float64(i))*(s[i+1]-s[i])
}

// Sum of x.
func Sum(x []float64) (t float64) {
	for _, v := range x {
		t += v
	}
	return
}

// Shift is how far one sample sits from another.
type Shift struct {
	Est    float64 // Hodges-Lehmann estimate: the median of every after-minus-before difference
	Lo, Hi float64 // an interval that holds the true shift as often as was asked for
}

// Moved reports whether the interval rules out "no change".
func (s Shift) Moved() bool { return s.Lo > 0 || s.Hi < 0 }

// Compare estimates how far after moved from before; both are in the order they were measured. The interval inverts
// the Mann-Whitney test, which holds the true shift with a chance of sure, such as .95, when every run is an
// independent draw. CI runs aren't: those that share an hour, a busy pool of runners or somebody's change move
// together. So the interval is made as much wider as these values call for; see together.
func Compare(before, after []float64, sure float64) Shift {
	s, d := Shift{Lo: math.Inf(-1), Hi: math.Inf(1)}, differences(before, after)
	if len(d) == 0 {
		return s
	}
	s.Est = middle(d)
	if k := critical(len(before), len(after), (1-sure)/2); k > 0 {
		wider := together(before, after, s.Est, sure)
		s.Lo, s.Hi = s.Est-wider*(s.Est-d[k-1]), s.Est+wider*(d[len(d)-k]-s.Est)
	}
	return s
}

// together returns how much wider than for independent draws the interval around a shift has to be. It takes the shift
// out and shuffles the values in blocks of neighbours: where neighbours move together, the rank sum of the first group
// then varies more than theory says. A few blocks measure that badly, hence Student's t instead of the normal.
func together(before, after []float64, shift, sure float64) float64 {
	x := slices.Clone(before)
	for _, v := range after {
		x = append(x, v-shift)
	}
	const tries = 500
	r, squares := newBlocks(ranks(x)), 0.0
	for range tries {
		z := apart(r.shuffle()[:len(before)], len(x))
		squares += z * z
	}
	normal := math.Sqrt2 * math.Erfinv(sure)
	return max(1, math.Sqrt(squares/tries)) * student(normal, len(r.order)-1) / normal
}

// student returns the t quantile with df degrees of freedom that goes with a normal one (Abramowitz and Stegun 26.7.5).
func student(z float64, df int) float64 {
	v, z2 := float64(max(1, df)), z*z
	return z + z*(z2+1)/(4*v) + z*(5*z2*z2+16*z2+3)/(96*v*v) + z*(3*z2*z2*z2+19*z2*z2+17*z2-15)/(384*v*v*v)
}

func differences(before, after []float64) []float64 {
	d := make([]float64, 0, len(before)*len(after))
	for _, a := range after {
		for _, b := range before {
			d = append(d, a-b)
		}
	}
	slices.Sort(d)
	return d
}

func middle(sorted []float64) float64 {
	n := len(sorted)
	return (sorted[n/2] + sorted[(n-1)/2]) / 2
}

type sizes struct {
	m, n int
	tail float64
}

var criticals sync.Map // sizes -> int

// critical returns the largest k with P(U <= k-1) <= tail when nothing changed, for samples of m and n; 0 if none.
func critical(m, n int, tail float64) int {
	if m == 0 || n == 0 {
		return 0
	}
	if k, ok := criticals.Load(sizes{m, n, tail}); ok {
		return k.(int)
	}
	k := 0
	if m > 40 || n > 40 {
		fm, fn := float64(m), float64(n)
		k = max(0, int(math.Floor(fm*fn/2-math.Sqrt2*math.Erfinv(1-2*tail)*math.Sqrt(fm*fn*(fm+fn+1)/12))))
	} else {
		k = exactCritical(m, n, tail)
	}
	criticals.Store(sizes{m, n, tail}, k)
	return k
}

// exactCritical counts, by adding one rank at a time, how many ways m of the m+n ranks reach each rank sum.
// Only additions of positive numbers, so float64 keeps the counts accurate.
func exactCritical(m, n int, tail float64) int {
	base, most := m*(m+1)/2, m*n/2
	ways := make([][]float64, m+1)
	for j := range ways {
		ways[j] = make([]float64, base+most+1)
	}
	ways[0][0] = 1
	for r := 1; r <= m+n; r++ {
		for j := min(m, r); j >= 1; j-- {
			for s := base + most; s >= r; s-- {
				ways[j][s] += ways[j-1][s-r]
			}
		}
	}
	total := 1.0
	for i := 1; i <= m; i++ {
		total = total * float64(n+i) / float64(i)
	}
	below := 0.0
	for u := 0; u <= most; u++ {
		below += ways[m][base+u]
		if below/total > tail {
			return u
		}
	}
	return most
}

// ChangePoint finds the split that best separates x into two levels, leaving at least edge values on each side.
// k is the index where the second level starts. p is the chance of a split this clear in a series with no change:
// x is shuffled in blocks of about sqrt(n) neighbours, cut at a random offset, so runs that move together stay
// together and don't pass for a change. Shuffling single values instead calls a quarter of such series changed.
func ChangePoint(x []float64, edge int) (k int, p float64) {
	n := len(x)
	if n < 2*edge || edge < 1 {
		return 0, 1
	}
	r := ranks(x)
	z, k := split(r, edge)
	if k == 0 || z == 0 {
		return 0, 1
	}
	const tries = 5000
	b, worse := newBlocks(r), 0
	for t := 1; t <= tries; t++ {
		if got, _ := split(b.shuffle(), edge); got >= z {
			if worse++; worse == 20 {
				return k, float64(worse+1) / float64(t+1)
			}
		}
	}
	return k, float64(worse+1) / (tries + 1)
}

// Elsewhere returns where a series that changes level does so most clearly, when that is some way from the given place
// and clearer than there. It returns 0 otherwise.
func Elsewhere(x []float64, at int) int {
	r, n := ranks(x), len(x)
	_, k := split(r, max(4, n/12))
	if away := math.Abs(float64(k - at)); k == 0 || away <= max(4, .1*float64(n)) || apart(r[:k], n) <= apart(r[:at], n)+.5 {
		return 0
	}
	return k
}

// Drop returns the place from which a series is lower for good, or 0. Values of one unit, such as the pushes to a branch,
// say much the same thing, so a unit counts once on either side. chance is how often a given place would pass for a drop
// when nothing changed. A fall of less than a quarter isn't one.
func Drop(x []float64, unit []string, chance float64) int {
	const least = 5
	r, n, sum, most, at := ranks(x), len(x), 0.0, 0.0, 0
	for i := 1; i <= n-least; i++ {
		if sum += r[i-1]; i < least {
			continue
		}
		fi, fn := float64(i), float64(n)
		if z := (sum - fi*(fn+1)/2) / math.Sqrt(fi*(fn-fi)); z > most {
			most, at = z, i
		}
	}
	if at == 0 {
		return 0
	}
	before, after := perUnit(x[:at], unit[:at]), perUnit(x[at:], unit[at:])
	low, late := .75*Sum(before)/float64(len(before)), after[len(after)-max(1, len(after)/3):]
	if Sum(after)/float64(len(after)) > low || Sum(late)/float64(len(late)) > low { // or it has come back up
		return 0
	}
	above := 0.0 // Mann-Whitney's U
	for _, a := range after {
		for _, b := range before {
			if a > b {
				above++
			} else if a == b {
				above += .5
			}
		}
	}
	if above >= float64(critical(len(after), len(before), chance)) {
		return 0
	}
	return at
}

// perUnit returns the mean of every unit's values.
func perUnit(x []float64, unit []string) (out []float64) {
	place, n := map[string]int{}, []float64(nil)
	for i, u := range unit {
		k, seen := place[u]
		if !seen {
			k, place[u] = len(out), len(out)
			out, n = append(out, 0), append(n, 0)
		}
		n[k]++
		out[k] += (x[i] - out[k]) / n[k]
	}
	return
}

// blocks puts a series in other orders in which most neighbours stay together: it moves whole blocks of about sqrt(n).
type blocks struct {
	x, out []float64
	order  []int
	size   int
	rng    *rand.Rand
}

func newBlocks(x []float64) *blocks {
	size := max(1, int(math.Round(math.Sqrt(float64(len(x))))))
	return &blocks{x: x, size: size, order: make([]int, (len(x)+size-1)/size), rng: rand.New(rand.NewPCG(1, uint64(len(x))))}
}

// shuffle returns another order, valid until the next call.
func (b *blocks) shuffle() []float64 {
	for i := range b.order {
		b.order[i] = i
	}
	b.rng.Shuffle(len(b.order), func(i, j int) { b.order[i], b.order[j] = b.order[j], b.order[i] })
	n := len(b.x)
	from := b.rng.IntN(n)
	b.out = b.out[:0]
	for _, o := range b.order {
		for i := o * b.size; i < min(n, (o+1)*b.size); i++ {
			b.out = append(b.out, b.x[(from+i)%n])
		}
	}
	return b.out
}

func split(r []float64, edge int) (best float64, at int) {
	sum := 0.0
	for i := 1; i < len(r); i++ {
		sum += r[i-1]
		if i < edge || i > len(r)-edge {
			continue
		}
		if z := score(sum, i, len(r)); z > best {
			best, at = z, i
		}
	}
	return
}

// apart returns how far the first ranks of n are from what chance gives, in standard deviations.
func apart(first []float64, n int) float64 { return score(Sum(first), len(first), n) }

func score(sum float64, k, n int) float64 {
	fk, fn := float64(k), float64(n)
	return math.Abs(sum-fk*(fn+1)/2) / math.Sqrt(fk*(fn-fk)*(fn+1)/12)
}

func ranks(x []float64) []float64 {
	o := make([]int, len(x))
	for i := range o {
		o[i] = i
	}
	slices.SortStableFunc(o, func(a, b int) int {
		switch {
		case x[a] < x[b]:
			return -1
		case x[a] > x[b]:
			return 1
		}
		return 0
	})
	r := make([]float64, len(x))
	for i := 0; i < len(o); {
		j := i
		for j+1 < len(o) && x[o[j+1]] == x[o[i]] {
			j++
		}
		for q := i; q <= j; q++ {
			r[o[q]] = float64(i+j)/2 + 1
		}
		i = j + 1
	}
	return r
}

// TwoSpeeds splits x where it falls into a fast and a slow group: a gap of at least 5 seconds, with the slow side
// at least twice the fast one and neither side under a tenth of the values (or 5).
func TwoSpeeds(x []float64) (fast, slowFrom float64, ok bool) {
	s := slices.Clone(x)
	slices.Sort(s)
	edge, gap, k := max(5, len(s)/10), 0.0, 0
	for i := edge; i <= len(s)-edge; i++ {
		if g := s[i] - s[i-1]; g > gap {
			gap, k = g, i
		}
	}
	if k == 0 || gap < 5 || s[k] < 2*s[k-1] {
		return 0, 0, false
	}
	return Median(s[:k]), s[k], true
}

// MoreOften returns the chance of seeing b or more hits in m tries when they come as often as a hits in n tries did
// (one-sided Fisher exact test). Small means the rate rose.
func MoreOften(a, n, b, m int) float64 {
	hits, total, p := a+b, n+m, 0.0
	for x := b; x <= min(m, hits); x++ {
		if hits-x <= n {
			p += math.Exp(choose(m, x) + choose(n, hits-x) - choose(total, hits))
		}
	}
	return min(1, p)
}

func choose(n, k int) float64 {
	a, _ := math.Lgamma(float64(n + 1))
	b, _ := math.Lgamma(float64(k + 1))
	c, _ := math.Lgamma(float64(n - k + 1))
	return a - b - c
}

// Stretch finds where hits come together: a row of tries in which nearly every unit hits each time, though elsewhere so
// few do that luck gives such a row with less than this chance. Tries of the same unit count as one. It returns the
// first try of the row and the one after its last, or zeros.
func Stretch(hit []bool, unit []string, chance float64) (from, to int) {
	const least = 3 // units
	place, of, total := map[string]int{}, make([]int, len(unit)), 0
	for i, u := range unit {
		k, seen := place[u]
		if !seen {
			k, place[u] = len(place), len(place)
		}
		if of[i] = k; hit[i] {
			total++
		}
	}
	const (
		always = 1 + iota
		notAlways
	)
	state := make([]uint8, len(place))
	for i := range hit {
		if !hit[i] {
			continue
		}
		clear(state)
		hits, others, inside := 0, 0, 0 // the units that always hit, the rest, and the tries that did
		for j := i; j < len(hit) && 4*others <= hits+len(hit)-j; j++ {
			switch u := of[j]; {
			case hit[j]:
				if inside++; state[u] == 0 {
					state[u], hits = always, hits+1
				}
			case state[u] == 0:
				state[u], others = notAlways, others+1
			case state[u] == always:
				state[u], hits, others = notAlways, hits-1, others+1
			}
			if !hit[j] || hits < least || 4*others > hits {
				continue
			}
			rate := float64(total-inside+1) / float64(len(hit)-(j-i+1)+2)
			if p := float64(len(hit)) * atLeast(hits, hits+others, rate); p < chance {
				chance, from, to = p, i, j+1
			}
		}
	}
	return
}

// atLeast returns the chance of k or more hits in n tries that each hit at this rate.
func atLeast(k, n int, rate float64) (p float64) {
	term := math.Exp(choose(n, k) + float64(k)*math.Log(rate) + float64(n-k)*math.Log1p(-rate))
	for ; k <= n && term > 1e-6*p; k++ {
		p += term
		term *= float64(n-k) / float64(k+1) * rate / (1 - rate)
	}
	return min(1, p)
}
