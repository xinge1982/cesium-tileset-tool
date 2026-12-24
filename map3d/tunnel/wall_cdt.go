package tunnel

import (
	"cesium-tileset-tool/map3d/mgltf"
	"fmt"
	"math"
)

// 将上下边界配对的竖向长墙拆成局部片段，用 CDT 剖分并保留原始绕序。
// 索引始终引用原始三维坐标，避免弯曲长墙在单一平面投影后产生交叉或跨弯连接。
func triangulateTunnelWallCDT(pos [][3]float32) ([]uint32, error) {
	half := pairedTunnelWallHalf(pos)
	if half == 0 {
		return mgltf.CDTRingKeepWinding(pos)
	}
	n := half * 2
	indices := make([]uint32, 0, (half-1)*6)
	start := 0
	for end := 1; end < half; end++ {
		source := [4]uint32{uint32(start), uint32(end), uint32(n - 1 - end), uint32(n - 1 - start)}
		quad := [][3]float32{pos[source[0]], pos[source[1]], pos[source[2]], pos[source[3]]}
		if sameWallStationPoint(quad[0], quad[1]) && sameWallStationPoint(quad[3], quad[2]) {
			continue
		}
		local, err := triangulateWallSectionQuad(quad)
		if err != nil {
			return nil, fmt.Errorf("wall segment %d to %d: %w", start, end, err)
		}
		for _, index := range local {
			indices = append(indices, source[index])
		}
		start = end
	}
	if len(indices) == 0 {
		return nil, fmt.Errorf("CDT: wall has no nondegenerate segments")
	}
	return indices, nil
}

// 水平坐标量化为同一点时，允许断面间有微小高程噪声。
// 上下两端都满足时才复用上一断面，前后墙片共用同一条边。
func sameWallStationPoint(a, b [3]float32) bool {
	const heightTolerance = 0.00001 // 米
	return a[0] == b[0] && a[2] == b[2] && math.Abs(float64(a[1])-float64(b[1])) <= heightTolerance
}

// 判断墙面是否由反向排列的上下边界构成，返回每条边界的点数。
func pairedTunnelWallHalf(pos [][3]float32) int {
	n := len(pos)
	if n > 1 && pos[0] == pos[n-1] {
		n--
	}
	if n < 4 || n%2 != 0 {
		return 0
	}
	half := n / 2
	// ENU 坐标中，同经纬度不同高程的点会有毫米级水平偏移。
	const horizontalTolerance = 0.02
	sign := float64(pos[n-1][1]) - float64(pos[0][1])
	for i := 0; i < half; i++ {
		a, b := pos[i], pos[n-1-i]
		dx, dz := float64(a[0])-float64(b[0]), float64(a[2])-float64(b[2])
		dy := float64(b[1]) - float64(a[1])
		if math.Hypot(dx, dz) > horizontalTolerance || dy*sign <= 0 {
			return 0
		}
	}
	return half
}

// 在墙片自身的里程-高度平面执行 CDT，再将索引直接用于原始三维点。
// 避免毫米以下非共面墙片在主坐标轴投影中压缩掉有效的短边。
func triangulateWallSectionQuad(quad [][3]float32) ([]uint32, error) {
	bottom := math.Hypot(float64(quad[1][0])-float64(quad[0][0]), float64(quad[1][2])-float64(quad[0][2]))
	top := math.Hypot(float64(quad[2][0])-float64(quad[3][0]), float64(quad[2][2])-float64(quad[3][2]))
	length := math.Max(bottom, top)
	if length == 0 {
		return mgltf.CDTRingKeepWinding(quad)
	}
	projected := make([][3]float32, 4)
	for i, p := range quad {
		station := float32(0)
		if i == 1 || i == 2 {
			station = float32(length)
		}
		projected[i] = [3]float32{station, p[1] - quad[0][1], 0}
	}
	indices, err := mgltf.CDTRingKeepWinding(projected)
	if err != nil {
		return nil, err
	}
	return nondegenerateSpatialTriangles(quad, indices), nil
}
