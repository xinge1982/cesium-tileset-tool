package tunnel

import (
	"math"
	"testing"
)

func TestRoofUVTriangleSectionEdges(t *testing.T) {
	positions := [][3]float32{{0, 0, 0}, {1, 2, 0}, {0, 2, 0}}
	cases := []struct {
		name     string
		ids      []uint32
		stations [3]float64
	}{
		{"forward", []uint32{0, 1, 2}, [3]float64{0, 1, 0}},
		{"reversed", []uint32{2, 1, 0}, [3]float64{0, 1, 0}},
		{"clamped endpoint", []uint32{0, 1, 2}, [3]float64{0, 0, 0}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := roofTriangleSectionEdges(tc.ids, positions, tc.stations)
			seen := make(map[[2]uint32]bool)
			for _, edge := range got {
				if edge[0] > edge[1] {
					edge[0], edge[1] = edge[1], edge[0]
				}
				seen[edge] = true
			}
			if len(seen) != 2 || !seen[[2]uint32{0, 1}] || !seen[[2]uint32{0, 2}] {
				t.Fatalf("wrong transverse edges: %v", got)
			}
		})
	}
}

func TestRoofUVTriangleWeldedVertices(t *testing.T) {
	positions := [][3]float32{{0, 0, 0}, {0, 2, 0}}
	graph := make(roofSectionGraph)
	line := &tunnelCenterline{points: [][3]float32{{0, 0, 0}, {10, 0, 0}}, stations: []float64{0, 10}}
	if err := graph.addQuad([]uint32{0, 1, 1}, positions, line, true); err != nil {
		t.Fatal(err)
	}
	if len(graph) != 2 || graph[0][1] != 2 || graph[1][0] != 2 {
		t.Fatalf("welded triangle lost its transverse edge: %v", graph)
	}
	uv := [][2]float32{{0, -1}, {0, 1}}
	if err := graph.apply(uv, 1); err != nil {
		t.Fatal(err)
	}
	if uv[0][1] != 0 || uv[1][1] != 2 {
		t.Fatalf("wrong transverse texture length: %v", uv)
	}
}

func TestRoofUVTriangleAndQuadCompatibility(t *testing.T) {
	positions := [][3]float32{{0, 0, 0}, {1, 2, 0}, {0, 2, 0}}
	line := &tunnelCenterline{points: [][3]float32{{0, 0, 0}, {10, 0, 0}}, stations: []float64{0, 10}}
	graph := make(roofSectionGraph)
	if err := graph.addQuad([]uint32{0, 1, 2}, positions, line, true); err != nil {
		t.Fatal(err)
	}
	uv := [][2]float32{{0, 0}, {1, 2}, {0, 2}}
	if err := graph.apply(uv, 1); err != nil {
		t.Fatal(err)
	}
	if math.Abs(float64(uv[1][1])-math.Sqrt(5)) > 1e-6 || uv[2][1] != 2 {
		t.Fatalf("triangle UV did not use 3D transverse lengths: %v", uv)
	}
	quad := [][3]float32{{0, 0, 0}, {1, 0, 0}, {1, 2, 0}, {0, 2, 0}}
	qgraph := make(roofSectionGraph)
	if err := qgraph.addQuad([]uint32{0, 1, 2, 3}, quad, line, true); err != nil {
		t.Fatal(err)
	}
	if len(qgraph) != 4 || qgraph[1][2] != 2 || qgraph[3][0] != 2 {
		t.Fatalf("existing ordered quad UV changed: %v", qgraph)
	}
}
