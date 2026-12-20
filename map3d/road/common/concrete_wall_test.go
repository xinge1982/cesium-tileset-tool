package common

import "testing"

func TestConcreteWallMeshRectangularSection(t *testing.T) {
	const width, height = float32(.30), float32(1)
	line := LocalLine{Points: [][3]float32{{0, 5, 0}, {10, 6, 0}}}
	for _, direction := range []int{1, 2} {
		positions, _, _, indices, err := buildConcreteWallMesh(line, width, height, direction)
		if err != nil {
			t.Fatal(err)
		}
		// Check that the full rectangular section is capped at each end.
		caps := map[float32]bool{}
		for i := 0; i < len(indices); i += 3 {
			x := positions[indices[i]][0]
			if x == positions[indices[i+1]][0] && x == positions[indices[i+2]][0] {
				caps[x] = true
			}
		}
		if !caps[0] || !caps[10] {
			t.Fatalf("direction %d: missing an end cap: %v", direction, caps)
		}
		seen := make(map[[3]float32]bool)
		for _, p := range positions {
			seen[p] = true
		}
		outer := width
		if direction == 2 {
			outer = -width
		}
		for _, base := range line.Points {
			for _, across := range []float32{0, outer} {
				for _, up := range []float32{0, height} {
					p := [3]float32{base[0], base[1] + up, across}
					if !seen[p] {
						t.Fatalf("direction %d: missing rectangular corner %v", direction, p)
					}
				}
			}
		}
	}
}
