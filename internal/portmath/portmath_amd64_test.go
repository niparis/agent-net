//go:build amd64 && !amd64.v3

package portmath

import (
	"math"
	"testing"
)

// On amd64 below v3, Go never fuses, so math gives the reference bits: the
// functions here give exactly those, and a drawing on amd64 does not change.
func TestSameAsMathOnAMD64(t *testing.T) {
	xs := sweep()
	for i, x := range xs {
		y := xs[(i*7+3)%len(xs)]
		for _, c := range []struct {
			name      string
			got, want float64
		}{
			{"Sin", Sin(x), math.Sin(x)},
			{"Cos", Cos(x), math.Cos(x)},
			{"Atan2", Atan2(y, x), math.Atan2(y, x)},
			{"Hypot", Hypot(x, y), math.Hypot(x, y)},
			{"Lerp", Lerp(x, y, .3), x + (y-x)*.3},
		} {
			if math.Float64bits(c.got) != math.Float64bits(c.want) {
				t.Fatalf("%s(%v, %v) = %v, math gives %v", c.name, x, y, c.got, c.want)
			}
		}
	}
}
