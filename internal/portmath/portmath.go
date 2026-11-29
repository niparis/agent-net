// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file of the Go project.
//
// Sin, Cos and Atan2 are the code of Go's math package (from the Cephes Math
// Library), with every product rounded on its own.

// Package portmath gives the same float64 results on every CPU.
//
// Go may fuse x*y+z into one instruction (FMA). arm64 does, amd64 does not, so
// a drawing could shift by a pixel between a Mac and Linux. Go's math package
// is compiled the same way, and its Hypot is assembly on amd64 only. The
// functions here round every product on its own (an explicit float64
// conversion stops the fusion) and give the bits that math gives on amd64.
// Code that must draw the same on every CPU uses them, and wraps its own
// products the same way: float64(a*b) + c.
package portmath

import "math"

// Hypot returns Sqrt(p*p + q*q) the way the amd64 assembly of math.Hypot
// computes it: max * Sqrt(1 + (min/max)**2).
func Hypot(p, q float64) float64 {
	p, q = math.Abs(p), math.Abs(q)
	switch {
	case math.IsInf(p, 1) || math.IsInf(q, 1):
		return math.Inf(1)
	case math.IsNaN(p) || math.IsNaN(q):
		return math.NaN()
	}
	if p < q {
		p, q = q, p
	}
	if p == 0 {
		return 0
	}
	q = q / p
	// The caller may add to the result, so the last product is rounded too.
	return float64(p * math.Sqrt(1+float64(q*q)))
}

// Lerp returns a + (b-a)*t. It is inlined, so a and b may be products the
// caller did not round: they are rounded here too.
func Lerp(a, b, t float64) float64 {
	a, b = float64(a), float64(b)
	return a + float64((b-a)*t)
}

// reduceThreshold is where math needs Payne-Hanek reduction. A drawing never
// turns that far, so larger angles use math as it is.
const reduceThreshold = 1 << 29

var sinCoef = [6]float64{
	1.58962301576546568060e-10,
	-2.50507477628578072866e-8,
	2.75573136213857245213e-6,
	-1.98412698295895385996e-4,
	8.33333333332211858878e-3,
	-1.66666666666666307295e-1,
}

var cosCoef = [6]float64{
	-1.13585365213876817300e-11,
	2.08757008419747316778e-9,
	-2.75573141792967388112e-7,
	2.48015872888517045348e-5,
	-1.38888888888730564116e-3,
	4.16666666666665929218e-2,
}

// horner evaluates ((((c0*z+c1)*z+c2)*z+c3)*z+c4)*z+c5.
func horner(z float64, c *[6]float64) float64 {
	p := float64(c[0]*z) + c[1]
	for _, k := range c[2:] {
		p = float64(p*z) + k
	}
	return p
}

// octant maps x >= 0 to its octant j (0 to 7) and the rest z, with the
// extended precision reduction of math.
func octant(x float64) (uint64, float64) {
	const (
		PI4A = 7.85398125648498535156e-1
		PI4B = 3.77489470793079817668e-8
		PI4C = 2.69515142907905952645e-15
	)
	j := uint64(x * (4 / math.Pi))
	y := float64(j)
	if j&1 == 1 {
		j++
		y++
	}
	j &= 7
	z := x - float64(y*PI4A)
	z = z - float64(y*PI4B)
	z = z - float64(y*PI4C)
	return j, z
}

func sinPoly(z, zz float64) float64 { return z + float64(float64(z*zz)*horner(zz, &sinCoef)) }

func cosPoly(zz float64) float64 {
	return (1.0 - float64(0.5*zz)) + float64(float64(zz*zz)*horner(zz, &cosCoef))
}

// Sin returns the sine of the radian argument x, as math.Sin does on amd64.
func Sin(x float64) float64 {
	if x == 0 || math.IsNaN(x) || math.IsInf(x, 0) || math.Abs(x) >= reduceThreshold {
		return math.Sin(x)
	}
	sign := false
	if x < 0 {
		x = -x
		sign = true
	}
	j, z := octant(x)
	if j > 3 {
		sign = !sign
		j -= 4
	}
	zz := z * z
	var y float64
	if j == 1 || j == 2 {
		y = cosPoly(zz)
	} else {
		y = sinPoly(z, zz)
	}
	if sign {
		y = -y
	}
	return y
}

// Cos returns the cosine of the radian argument x, as math.Cos does on amd64.
func Cos(x float64) float64 {
	if math.IsNaN(x) || math.IsInf(x, 0) || math.Abs(x) >= reduceThreshold {
		return math.Cos(x)
	}
	sign := false
	x = math.Abs(x)
	j, z := octant(x)
	if j > 3 {
		j -= 4
		sign = !sign
	}
	if j > 1 {
		sign = !sign
	}
	zz := z * z
	var y float64
	if j == 1 || j == 2 {
		y = sinPoly(z, zz)
	} else {
		y = cosPoly(zz)
	}
	if sign {
		y = -y
	}
	return y
}

// xatan evaluates a series valid in the range [0, 0.66].
func xatan(x float64) float64 {
	const (
		P0 = -8.750608600031904122785e-01
		P1 = -1.615753718733365076637e+01
		P2 = -7.500855792314704667340e+01
		P3 = -1.228866684490136173410e+02
		P4 = -6.485021904942025371773e+01
		Q0 = +2.485846490142306297962e+01
		Q1 = +1.650270098316988542046e+02
		Q2 = +4.328810604912902668951e+02
		Q3 = +4.853903996359136964868e+02
		Q4 = +1.945506571482613964425e+02
	)
	z := float64(x * x)
	num := float64(P0*z) + P1
	num = float64(num*z) + P2
	num = float64(num*z) + P3
	num = float64(num*z) + P4
	den := z + Q0
	den = float64(den*z) + Q1
	den = float64(den*z) + Q2
	den = float64(den*z) + Q3
	den = float64(den*z) + Q4
	z = float64(z*num) / den
	return float64(x*z) + x
}

// satan reduces its positive argument to the range [0, 0.66] and calls xatan.
func satan(x float64) float64 {
	const (
		Morebits = 6.123233995736765886130e-17 // pi/2 = PIO2 + Morebits
		Tan3pio8 = 2.41421356237309504880      // tan(3*pi/8)
	)
	if x <= 0.66 {
		return xatan(x)
	}
	if x > Tan3pio8 {
		return math.Pi/2 - xatan(1/x) + Morebits
	}
	return math.Pi/4 + xatan((x-1)/(x+1)) + 0.5*Morebits
}

// Atan2 returns the arc tangent of y/x, as math.Atan2 does on amd64.
func Atan2(y, x float64) float64 {
	if math.IsNaN(y) || math.IsNaN(x) || y == 0 || x == 0 || math.IsInf(x, 0) || math.IsInf(y, 0) {
		return math.Atan2(y, x) // the special cases have exact answers
	}
	q := y / x
	switch {
	case q == 0:
	case q > 0:
		q = satan(q)
	default:
		q = -satan(-q)
	}
	if x < 0 {
		if q <= 0 {
			return q + math.Pi
		}
		return q - math.Pi
	}
	return q
}
