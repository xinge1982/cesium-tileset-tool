package common

import (
	"math"
	"testing"
)

func TestGuardrailTemplateOutsideCorner(t *testing.T) {
	// A right turn places a template with positive Z on the outside.
	line := LocalLine{Points: [][3]float32{{0, 0, 0}, {8, 0, 0}, {8, 0, -8}}}
	dimensions := GuardrailTemplateDimensions{Length: 4, MinZ: 0, MaxZ: .72}
	batch := GuardrailTemplateLine(line, dimensions, false)
	if len(batch) != 4 {
		t.Fatalf("expected four instances, got %d", len(batch))
	}
	for i, want := range []float32{1, 1.18, 1.18, 1} {
		scale := batch[i].Scale
		if math.Abs(float64(scale[0]-want)) > 1e-5 || scale[1] != 1 || scale[2] != 1 {
			t.Fatalf("instance %d has scale %v, want [%f 1 1]", i, scale, want)
		}
	}
	assertPoint := func(p, want [3]float32) {
		t.Helper()
		for i := range p {
			if math.Abs(float64(p[i]-want[i])) > 1e-5 {
				t.Fatalf("point = %v, want %v", p, want)
			}
		}
	}
	// Both segments cover the outer miter intersection in world space.
	a, b := batch[1], batch[2]
	assertPoint(transformImportedPosition(modelNodeTransform(a), [3]float32{4, 0, .72}), [3]float32{8.72, 0, .72})
	assertPoint(transformImportedPosition(modelNodeTransform(b), [3]float32{0, 0, .72}), [3]float32{8.72, 0, .72})

	for i, tr := range GuardrailTemplateLine(line, dimensions, true) {
		if tr.Scale != [3]float32{1, 1, 1} {
			t.Fatalf("inside-only template instance %d has unexpected extension: %v", i, tr.Scale)
		}
	}
}

func TestGuardrailTemplateShortCornerOverlap(t *testing.T) {
	dimensions := GuardrailTemplateDimensions{Length: 4, MinZ: -.36, MaxZ: .36}
	short := [3]float32{.12, 0, 0}
	if got := guardrailCornerOverlap([3]float32{}, short, [3]float32{.02, 0, -.02}, dimensions, false); got <= 0 || got > .06 {
		t.Fatalf("short sharp corner overlap %f exceeds the short segment allowance", got)
	}
	if got := guardrailCornerOverlap([3]float32{}, short, [3]float32{.24, 0, 0}, dimensions, false); got != 0 {
		t.Fatalf("straight segments gained an overlap of %f", got)
	}
}
