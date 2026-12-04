package tunnel

import (
	"fmt"
	"math"
)

type roofSectionGraph map[uint32]map[uint32]float64

// 从屋顶面识别横断面边，兼容一侧收拢为三角形的端部面，按三维边长累计横向 UV。
func (graph roofSectionGraph) addQuad(ids []uint32, positions [][3]float32, line *tunnelCenterline, orderedSections bool) error {
	if len(ids) != 3 && len(ids) != 4 {
		return fmt.Errorf("centerline roof UV requires triangle or quadrilateral patches, got %d vertices", len(ids))
	}
	if line == nil {
		return fmt.Errorf("centerline roof UV requires a centerline")
	}
	for _, id := range ids {
		if uint64(id) >= uint64(len(positions)) {
			return fmt.Errorf("roof UV vertex index %d exceeds position count %d", id, len(positions))
		}
	}
	if len(ids) == 3 {
		var stations [3]float64
		for i, id := range ids {
			stations[i], _ = line.coordinates(positions[id])
		}
		edges := roofTriangleSectionEdges(ids, positions, stations)
		for _, edge := range edges {
			graph.addSectionEdge(edge[0], edge[1], positions)
		}
		return nil
	}
	var s [4]float64
	for i, id := range ids {
		s[i], _ = line.coordinates(positions[id])
	}
	length := func(a, b int) float64 {
		p, q := positions[ids[a]], positions[ids[b]]
		return math.Sqrt(math.Pow(float64(p[0])-float64(q[0]), 2) + math.Pow(float64(p[1])-float64(q[1]), 2) + math.Pow(float64(p[2])-float64(q[2]), 2))
	}
	score := func(a, b int) float64 {
		d := length(a, b)
		if d < 1e-9 {
			return 0
		}
		return math.Abs(s[a]-s[b]) / d
	}
	edges := [][2]int{{0, 1}, {2, 3}}
	if orderedSections || score(0, 1)+score(2, 3) > score(1, 2)+score(3, 0) {
		edges = [][2]int{{1, 2}, {3, 0}}
	}
	for _, edge := range edges {
		graph.addSectionEdge(ids[edge[0]], ids[edge[1]], positions)
	}
	return nil
}

// roofTriangleSectionEdges 为收拢的四边形识别两条横断面边。
// 三角形只删除了重复的纵向端点，另外两条横断面边仍需进入 UV 图。
// 此处不增加几何顶点、不改动三角剖分，也不依赖多边形顺/逆时针。
func roofTriangleSectionEdges(ids []uint32, positions [][3]float32, stations [3]float64) [][2]uint32 {
	unique := make([]uint32, 0, 3)
	for _, id := range ids {
		found := false
		for _, old := range unique {
			if old == id {
				found = true
				break
			}
		}
		if !found {
			unique = append(unique, id)
		}
	}
	// 5mm 顶点焊接后，端部面可能只剩一条横断面边。
	if len(unique) < 2 {
		return nil
	}
	if len(unique) == 2 {
		return [][2]uint32{{unique[0], unique[1]}}
	}
	pairs := [3][2]int{{0, 1}, {1, 2}, {2, 0}}
	longitudinal := 0
	bestScore := -1.0
	bestLength := math.Inf(1)
	for i, edge := range pairs {
		a, b := edge[0], edge[1]
		p, q := positions[ids[a]], positions[ids[b]]
		dx := float64(p[0]) - float64(q[0])
		dy := float64(p[1]) - float64(q[1])
		dz := float64(p[2]) - float64(q[2])
		length := math.Sqrt(dx*dx + dy*dy + dz*dz)
		score := 0.0
		if length > 1e-12 {
			score = math.Abs(stations[a]-stations[b]) / length
		}
		// 中线端点处投影里程可能全部相同；此时短边是未收拢的纵向边。
		// 同分时也用短边作为稳定的决定条件，反转绕序后仍识别相同的边。
		if score > bestScore+1e-12 || (math.Abs(score-bestScore) <= 1e-12 && length < bestLength) {
			longitudinal, bestScore, bestLength = i, score, length
		}
	}
	edges := make([][2]uint32, 0, 2)
	for i, edge := range pairs {
		if i != longitudinal {
			edges = append(edges, [2]uint32{ids[edge[0]], ids[edge[1]]})
		}
	}
	return edges
}

// addSectionEdge 记录实际三维边长；重复焊接顶点和零长度边不进入 UV 图。
func (graph roofSectionGraph) addSectionEdge(a, b uint32, positions [][3]float32) {
	if a == b {
		return
	}
	p, q := positions[a], positions[b]
	dx := float64(p[0]) - float64(q[0])
	dy := float64(p[1]) - float64(q[1])
	dz := float64(p[2]) - float64(q[2])
	length := math.Sqrt(dx*dx + dy*dy + dz*dz)
	if length <= 1e-12 {
		return
	}
	if graph[a] == nil {
		graph[a] = make(map[uint32]float64)
	}
	if graph[b] == nil {
		graph[b] = make(map[uint32]float64)
	}
	graph[a][b] = length
	graph[b][a] = length
}

// 每条横断面从有符号横向坐标较小的一端起算，保留拱顶立面过渡带的纹理长度。
func (graph roofSectionGraph) apply(uv [][2]float32, repeatV float64) error {
	seen := make(map[uint32]bool)
	for seed := range graph {
		if seen[seed] {
			continue
		}
		stack := []uint32{seed}
		seen[seed] = true
		var component, ends []uint32
		for len(stack) > 0 {
			node := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			component = append(component, node)
			if len(graph[node]) == 1 {
				ends = append(ends, node)
			}
			for next := range graph[node] {
				if !seen[next] {
					seen[next] = true
					stack = append(stack, next)
				}
			}
		}
		distance := make(map[uint32]float64, len(component))
		done := make(map[uint32]bool, len(component))
		minimum := seed
		for _, node := range component {
			distance[node] = math.Inf(1)
			if uv[node][1] < uv[minimum][1] {
				minimum = node
			}
		}
		// 近邻焊接可使极短末端断面合并；从每个左侧端点同时起算，避免纹理绕回。
		sources := 0
		for _, node := range ends {
			if uv[node][1] <= 0 {
				distance[node] = 0
				sources++
			}
		}
		if sources == 0 {
			distance[minimum] = 0
		}
		for range component {
			best := math.Inf(1)
			node := seed
			for _, candidate := range component {
				if !done[candidate] && distance[candidate] < best {
					best = distance[candidate]
					node = candidate
				}
			}
			if math.IsInf(best, 1) {
				return fmt.Errorf("unreachable roof section vertex")
			}
			done[node] = true
			for next, length := range graph[node] {
				if best+length < distance[next] {
					distance[next] = best + length
				}
			}
		}
		for _, node := range component {
			uv[node][1] = float32(distance[node] / repeatV)
		}
	}
	return nil
}
