package stats

import (
	"fmt"
	"math"
	"math/rand/v2"
	"testing"
)

func TestAtLeast(t *testing.T) {
	for _, c := range []struct {
		k, n int
		rate float64
		want float64
	}{{3, 3, .1, .001}, {1, 2, .5, .75}, {0, 5, .3, 1}, {4, 5, .5, 6. / 32}, {2, 4, .25, .26171875}} {
		if got := atLeast(c.k, c.n, c.rate); math.Abs(got-c.want) > 1e-6 {
			t.Errorf("%d of %d at %v: %v, want %v", c.k, c.n, c.rate, got, c.want)
		}
	}
}

func TestStretch(t *testing.T) {
	each := func(n int) (unit []string) {
		for i := range n {
			unit = append(unit, fmt.Sprint(i))
		}
		return
	}
	hit := make([]bool, 100)
	for i := 40; i < 46; i++ {
		hit[i] = true
	}
	hit[7], hit[90] = true, true
	if from, to := Stretch(hit, each(100), .01); from != 40 || to != 46 {
		t.Errorf("six in a row: %d to %d", from, to)
	}
	hit[43] = false // one got through
	if from, to := Stretch(hit, each(100), .01); from != 40 || to != 46 {
		t.Errorf("five of six: %d to %d", from, to)
	}
	unit := each(100)
	for i := 40; i < 46; i++ { // all by one
		unit[i] = "stubborn"
	}
	if _, to := Stretch(hit, unit, .01); to != 0 {
		t.Error("one unit that keeps failing isn't everybody")
	}
	for i := range hit {
		hit[i] = i%2 == 0
	}
	if _, to := Stretch(hit, each(100), .05); to != 0 {
		t.Error("half of them all along")
	}
	if _, to := Stretch(nil, nil, .05); to != 0 {
		t.Error("nothing at all")
	}
}

// How often luck alone passes for a stretch, and how many real ones are found.
func TestStretchOdds(t *testing.T) {
	const tries, n = 400, 120
	for _, c := range []struct {
		rate  float64 // that fail anyway
		long  int     // the real stretch
		least int     // of a hundred found
	}{{.03, 4, 95}, {.1, 5, 90}, {.25, 8, 85}, {.5, 14, 60}} {
		wrong, found := 0, 0
		for try := range tries {
			rng := rand.New(rand.NewPCG(uint64(try), 5))
			hit, unit := make([]bool, n), make([]string, n)
			for i := range hit {
				hit[i], unit[i] = rng.Float64() < c.rate, fmt.Sprint(rng.IntN(70))
			}
			if _, to := Stretch(hit, unit, .05); to > 0 {
				wrong++
			}
			for i := range c.long {
				hit[50+i], unit[50+i] = true, fmt.Sprint("x", i)
			}
			if from, to := Stretch(hit, unit, .05); to > 0 && from < 50+c.long && to > 50 {
				found++
			}
		}
		if wrong*100 > 6*tries || found*100 < c.least*tries {
			t.Errorf("%.0f%% fail anyway: %.1f%% false alarms, and %.1f%% of stretches of %d found, want %d%%", 100*c.rate, 100*float64(wrong)/tries, 100*float64(found)/tries, c.long, c.least)
		}
	}
}
