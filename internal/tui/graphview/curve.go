package graphview

import (
	"math"

	"golang.org/x/image/vector"
)

// cubeTo is z.CubeTo with every product rounded on its own, so a curve breaks
// into the same points on every CPU (see package portmath). The steps are
// those of golang.org/x/image/vector, so amd64 draws what it drew before.
func cubeTo(z *vector.Rasterizer, bx, by, cx, cy, dx, dy float32) {
	ax, ay := z.Pen()
	devsq := devSquared(ax, ay, bx, by, dx, dy)
	if alt := devSquared(ax, ay, cx, cy, dx, dy); devsq < alt {
		devsq = alt
	}
	if devsq >= 0.333 {
		const tol = 3
		n := 1 + int(math.Sqrt(math.Sqrt(tol*float64(devsq))))
		t, nInv := float32(0), 1/float32(n)
		for i := 0; i < n-1; i++ {
			t += nInv
			abx, aby := lerp32(t, ax, ay, bx, by)
			bcx, bcy := lerp32(t, bx, by, cx, cy)
			cdx, cdy := lerp32(t, cx, cy, dx, dy)
			abcx, abcy := lerp32(t, abx, aby, bcx, bcy)
			bcdx, bcdy := lerp32(t, bcx, bcy, cdx, cdy)
			z.LineTo(lerp32(t, abcx, abcy, bcdx, bcdy))
		}
	}
	z.LineTo(dx, dy)
}

func lerp32(t, px, py, qx, qy float32) (x, y float32) {
	return px + float32(t*(qx-px)), py + float32(t*(qy-py))
}

// devSquared measures how curved the path a, b, c is; it sets how many lines
// approximate a curve.
func devSquared(ax, ay, bx, by, cx, cy float32) float32 {
	devx := ax - 2*bx + cx
	devy := ay - 2*by + cy
	return float32(devx*devx) + float32(devy*devy)
}
