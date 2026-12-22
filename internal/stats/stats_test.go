package stats

import (
	"math"
	"math/bits"
	"math/rand/v2"
	"testing"
)

func TestQuantile(t *testing.T) {
	for _, c := range []struct {
		x       []float64
		q, want float64
	}{{nil, .5, 0}, {[]float64{3}, .95, 3}, {[]float64{4, 1, 3, 2}, .5, 2.5}, {[]float64{1, 2, 3}, 1, 3}, {[]float64{0, 10}, .95, 9.5}} {
		if got := Quantile(c.x, c.q); got != c.want {
			t.Errorf("Quantile(%v, %v) = %v, want %v", c.x, c.q, got, c.want)
		}
	}
}

// The interval's critical value must match a count of every possible arrangement.
func TestCriticalMatchesEnumeration(t *testing.T) {
	for m := 1; m <= 7; m++ {
		for n := 1; n <= 7; n++ {
			total, at := 0, make([]int, m*n+1)
			for set := uint(0); set < 1<<(m+n); set++ {
				if bits.OnesCount(set) != m {
					continue
				}
				u, seen := 0, 0
				for r := 0; r < m+n; r++ {
					if set>>r&1 == 1 {
						u += r - seen
						seen++
					}
				}
				at[u]++
				total++
			}
			want, below := 0, 0
			for u := range at {
				below += at[u]
				if float64(below)/float64(total) > .025 {
					want = u
					break
				}
			}
			if got := exactCritical(m, n, .025); got != want {
				t.Errorf("exactCritical(%d, %d) = %d, want %d", m, n, got, want)
			}
		}
	}
}

func TestCompare(t *testing.T) {
	b, a := []float64{100, 101, 102, 103, 104}, []float64{50, 51, 52, 53, 54}
	if s := Compare(b, a, .95); s.Est != -50 || !s.Moved() || s.Hi >= 0 {
		t.Errorf("a clear drop: %+v", s)
	}
	if s := Compare(b, b, .95); s.Est != 0 || s.Moved() {
		t.Errorf("no change: %+v", s)
	}
	if s, surer := Compare(b, a, .95), Compare(b, a, .99); surer.Est != s.Est || surer.Hi < s.Hi || surer.Lo > s.Lo || !surer.Moved() {
		t.Errorf("99%% should give a wider interval than 95%%: %+v and %+v", surer, s)
	}
	if s := Compare(b[:3], a[:3], .95); s.Moved() {
		t.Errorf("3 runs a side can't rule anything out at 95%%: %+v", s)
	}
	if s := Compare(nil, a, .95); s.Moved() || !math.IsInf(s.Lo, -1) {
		t.Errorf("empty side: %+v", s)
	}
}

func TestCompareCoverage(t *testing.T) {
	rng, wrong := rand.New(rand.NewPCG(7, 7)), 0
	const tries = 4000
	for range tries {
		b, a := make([]float64, 8), make([]float64, 9)
		for i := range b {
			b[i] = rng.ExpFloat64() * 60
		}
		for i := range a {
			a[i] = rng.ExpFloat64() * 60
		}
		if Compare(b, a, .95).Moved() {
			wrong++
		}
	}
	if rate := float64(wrong) / tries; rate > .06 {
		t.Errorf("independent runs: %.1f%% false verdicts, want at most about 5%%", 100*rate)
	}
}

// drifting returns times where neighbours move together, as CI's do.
func drifting(rng *rand.Rand, n int, keep float64) []float64 {
	x, level := make([]float64, n), 0.0
	for i := range x {
		level = keep*level + rng.NormFloat64()*8
		x[i] = 300 + level + rng.NormFloat64()*5
	}
	return x
}

func TestCompareAllowsForDrift(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 9))
	const tries = 600
	for _, c := range []struct {
		n     int
		keep  float64
		most  float64 // false verdicts
		least float64 // real 15% improvements found
	}{{12, 0, .02, .95}, {12, .5, .06, .85}, {24, .5, .09, .95}, {48, .5, .09, .95}, {48, .85, .20, .90}} {
		wrong, plain, found := 0, 0, 0
		for range tries {
			x := drifting(rng, 2*c.n, c.keep)
			before, after := x[:c.n], x[c.n:]
			if Compare(before, after, .95).Moved() {
				wrong++
			}
			if d, k := differences(before, after), critical(c.n, c.n, .025); d[k-1] > 0 || d[len(d)-k] < 0 {
				plain++
			}
			for i := range after {
				after[i] -= 45
			}
			if Compare(before, after, .95).Hi < 0 {
				found++
			}
		}
		rate := func(n int) float64 { return float64(n) / tries }
		if rate(wrong) > c.most || rate(found) < c.least || c.keep > 0 && 2*wrong > plain+wrong/2 {
			t.Errorf("%d on each side, drift %.2f: %.1f%% false verdicts (%.1f%% if runs were taken as independent), %.1f%% of real changes found", c.n, c.keep, 100*rate(wrong), 100*rate(plain), 100*rate(found))
		}
	}
}

func TestStudent(t *testing.T) {
	for _, c := range []struct {
		z    float64
		df   int
		want float64
	}{{1.959964, 3, 3.182}, {1.959964, 6, 2.447}, {1.959964, 13, 2.160}, {2.575829, 5, 4.032}, {2.575829, 20, 2.845}} {
		if got := student(c.z, c.df); math.Abs(got-c.want) > .02*c.want {
			t.Errorf("student(%v, %d) = %.3f, want %.3f", c.z, c.df, got, c.want)
		}
	}
}

func TestElsewhere(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 6))
	there, told := 0, 0
	for range 200 {
		x := drifting(rng, 80, .3)
		for i := 40; i < 80; i++ {
			x[i] -= 30
		}
		if Elsewhere(x, 42) == 0 {
			there++
		}
		if k := Elsewhere(x, 60); k > 36 && k < 44 {
			told++
		}
	}
	if there < 198 || told < 195 {
		t.Errorf("a step at 40: taken for one at 42 %d times in 200, and told from one at 60 %d times", there, told)
	}
	if Elsewhere([]float64{1, 2, 3}, 1) != 0 || Elsewhere(nil, 0) != 0 {
		t.Error("too short to change")
	}
}

func TestChangePoint(t *testing.T) {
	rng := rand.New(rand.NewPCG(5, 5))
	x := make([]float64, 100)
	for i := range x {
		x[i] = 100 + rng.NormFloat64()*10
		if i >= 60 {
			x[i] += 40
		}
	}
	if k, p := ChangePoint(x, 10); k < 57 || k > 63 || p > .001 {
		t.Errorf("a step at 60: k=%d p=%v", k, p)
	}
	if k, p := ChangePoint(x[:15], 10); k != 0 || p != 1 {
		t.Errorf("too short: k=%d p=%v", k, p)
	}
	if k, p := ChangePoint(make([]float64, 50), 10); k != 0 || p != 1 {
		t.Errorf("a constant series: k=%d p=%v", k, p)
	}
	// Under p=0.01: few false alarms when neighbours move together a little or a lot, and a real +10% still found.
	for _, c := range []struct {
		n    int
		keep float64
		most int
	}{{60, .5, 8}, {90, .5, 8}, {150, .5, 8}, {90, .85, 20}, {150, .85, 20}} {
		wrong, found := 0, 0
		for range 200 {
			if _, p := ChangePoint(drifting(rng, c.n, c.keep), 10); p < .01 {
				wrong++
			}
			up := drifting(rng, c.n, .5)
			for i := c.n * 6 / 10; i < c.n; i++ {
				up[i] += 30
			}
			if _, p := ChangePoint(up, 10); p < .01 {
				found++
			}
		}
		if wrong > c.most || found < 180 {
			t.Errorf("n=%d keep=%.2f: %d of 200 false alarms (at most %d), %d of 200 real steps found", c.n, c.keep, wrong, c.most, found)
		}
	}
}

func TestTwoSpeeds(t *testing.T) {
	x := []float64{17, 18, 19, 18, 17, 20, 130, 128, 131, 133, 129}
	if fast, from, ok := TwoSpeeds(x); !ok || fast != 18 || from != 128 {
		t.Errorf("got %v %v %v", fast, from, ok)
	}
	for _, x := range [][]float64{nil, {1, 2}, {10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20}, {10, 10, 10, 10, 10, 10, 10, 10, 10, 10, 200}} {
		if _, _, ok := TwoSpeeds(x); ok {
			t.Errorf("%v has one speed", x)
		}
	}
}

func TestMoreOften(t *testing.T) {
	if p := MoreOften(1, 10, 9, 10); p > .01 {
		t.Errorf("1 of 10 to 9 of 10: p=%v", p)
	}
	if p := MoreOften(5, 10, 5, 10); p < .5 {
		t.Errorf("same rate: p=%v", p)
	}
	if p := MoreOften(0, 5, 0, 5); p != 1 {
		t.Errorf("no hits at all: p=%v", p)
	}
}
