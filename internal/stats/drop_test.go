package stats

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

func TestDrop(t *testing.T) {
	const n = 80
	series := func(seed uint64, of func(i int) float64) (x []float64, each, few []string) {
		rng := rand.New(rand.NewPCG(seed, 8))
		for i := range n {
			x, each, few = append(x, of(i)*(1+.15*rng.NormFloat64())), append(each, fmt.Sprint(i)), append(few, fmt.Sprint(i/20))
		}
		return
	}
	step := func(at int, to float64) func(int) float64 {
		return func(i int) float64 {
			if i < at {
				return 100
			}
			return to
		}
	}
	for name, c := range map[string]struct {
		of   func(int) float64
		want bool
	}{
		"halved":             {step(50, 50), true},
		"gone":               {step(50, 0), true},
		"near the end":       {step(70, 20), true},
		"too near the end":   {step(78, 0), false},
		"a sixth":            {step(50, 83), false},
		"higher":             {step(50, 200), false},
		"the same":           {step(0, 100), false},
		"gone and back":      {func(i int) float64 { return []float64{100, 20}[min(1, max(0, i/20-1)*max(0, 3-i/20))] }, false},
		"comes and goes":     {func(i int) float64 { return []float64{100, 0}[i%2] }, false},
		"never took a thing": {func(int) float64 { return 0 }, false},
	} {
		found := 0
		for seed := range uint64(20) {
			x, each, few := series(seed, c.of)
			k := Drop(x, each, .001)
			if k > 0 {
				found++
			}
			if c.want && (k == 0 || c.of(k+3) == 100 || c.of(k-4) != 100) {
				t.Errorf("%s: a drop at %d", name, k)
			}
			if Drop(x, few, .001) > 0 {
				t.Errorf("%s: four branches can't tell", name)
			}
		}
		if !c.want && found > 1 {
			t.Errorf("%s: %d of 20 series drop", name, found)
		}
	}
	if Drop(nil, nil, .001) != 0 || Drop([]float64{3, 1}, []string{"a", "b"}, .5) != 0 {
		t.Error("too short to drop")
	}
}
