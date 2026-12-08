package road

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"cesium-tileset-tool/cesium"
	"cesium-tileset-tool/map3d/road/common"
	"cesium-tileset-tool/mapmodel/aabb"

	"github.com/mmcloughlin/geohash"
	"github.com/qmuntal/gltf"
	log "github.com/sirupsen/logrus"
	"github.com/twpayne/go-geom"
	"github.com/twpayne/go-geom/encoding/geojson"
)

// Configure explicit database leaves or standalone fixed-precision slicing in one frame.
// OutputDir is the tileset directory itself. Precision zero defaults to six.
// Bound keeps complete WGS84 features; crossing features are excluded.
// BuildOptions defaults to DefaultBuildOptions; input centerlines are enabled.
type RoadSurfaceGeohashOptions struct {
	// Select intersecting original features without clipping their geometry.
	IntersectBound *[4]float64

	// Explicit database leaves override fixed precision; nil retains standalone slicing.
	Geohashes []string
	// Emit only leaf GLBs for a caller-owned tileset hierarchy.
	ModelsOnly        bool
	OutputDir         string
	Precision         int
	Bound             string
	TexturePath       string
	Materials         map[string]RoadMaterialOptions
	MaterialOverrides map[string]map[string]RoadMaterialOptions
	BuildOptions      *BuildOptions
}

type RoadSurfaceGeohashTile struct {
	Geohash        string
	GLBPath        string
	PrimitiveCount int
	GLBBytes       int
	// Bounds are local to Transform; callers aggregate their world-space equivalents.
	Box       [12]float64
	Transform [16]float64
}

type RoadSurfaceGeohashResult struct {
	TilesetPath                string
	Tiles                      []RoadSurfaceGeohashTile
	RoadCount, CenterlineCount int
	SourceArea, SlicedArea     float64
	SplitRoad                  bool
}

// Triangulate original polygons once, clip their
// meshes into projected geohash cells, and writes GLBs plus a root tileset.
// Inputs are WGS84 GeoJSON collections and are not mutated. No environment
// variables, test fixtures or testing.T are required. Existing output files are
// not removed; use a fresh directory when changing inputs or precision.
// Explicit leaves support adaptive depth; ModelsOnly leaves hierarchy ownership to the caller.
func BuildRoadSurfaceGeohashSlices(roads, centerlines *geojson.FeatureCollection, opt RoadSurfaceGeohashOptions) (*RoadSurfaceGeohashResult, error) {
	material, err := ResolveRoadMaterials(BuildTypeRoadSurface, string(BuildTypeRoadSurface), opt.TexturePath, opt.Materials, opt.MaterialOverrides)
	if err != nil {
		return nil, err
	}
	precision := opt.Precision
	if precision == 0 {
		precision = 6
	}
	if opt.Geohashes == nil && (precision < 4 || precision > 7) {
		return nil, fmt.Errorf("precision must be 4..7")
	}
	if opt.OutputDir == "" {
		return nil, fmt.Errorf("output directory is required")
	}
	if roads == nil {
		return nil, fmt.Errorf("road surface collection is required")
	}
	if centerlines == nil {
		centerlines = &geojson.FeatureCollection{}
	}
	if opt.Bound != "" {
		bound, err := ParseRoadSurfaceBound(opt.Bound)
		if err != nil {
			return nil, fmt.Errorf("input bound: %w", err)
		}
		roads = FilterRoadSurfaceInputBound(roads, bound)
		centerlines = FilterRoadSurfaceInputBound(centerlines, bound)
	}
	if opt.IntersectBound != nil {
		selected := *roads
		selected.Features = nil
		for _, f := range roads.Features {
			if f != nil && roadGeometryIntersectsBound(f.Geometry, *opt.IntersectBound) {
				selected.Features = append(selected.Features, f)
			}
		}
		roads = &selected
	}
	if len(roads.Features) == 0 {
		if opt.ModelsOnly {
			return &RoadSurfaceGeohashResult{}, nil
		}
		return nil, fmt.Errorf("no complete road surface features")
	}
	base, region, err := calcTileContextFromFeatureCollections(roads, centerlines)
	if err != nil {
		return nil, fmt.Errorf("road surface geohash slices: %w", err)
	}
	ctx := TileContext{TileID: "road-surface-geohash-source", Region: region, BasePoint: base, SRID: 4326, UseENU: true}
	options := DefaultBuildOptions()
	if opt.BuildOptions != nil {
		options = *opt.BuildOptions
	}
	options.UseInputCenterline = true
	builder, err := NewRoadTileBuilder(ctx, &options)
	if err != nil {
		return nil, fmt.Errorf("road surface geohash slices: %w", err)
	}
	builder.AddCenterlineFeatures(RoadCenterlineFeaturesFromGeoJSON(centerlines)...)
	sourceRuntime, err := builder.newRuntime(gltf.NewDocument())
	if err != nil {
		return nil, fmt.Errorf("road surface geohash slices: %w", err)
	}
	if err := builder.preloadCenterlines(sourceRuntime); err != nil {
		return nil, fmt.Errorf("road surface geohash slices: %w", err)
	}
	features := RoadSurfaceFeaturesFromGeoJSON(roads, opt.TexturePath)
	sourceMeshes := make([][]common.RoadSurfaceMesh, len(features))
	lastUpdate := time.Now()
	for i := range features {
		features[i].Material = material
		// Keep business fields, including fields beyond id/type.
		fields := featureFieldsFromGeoJSON(features[i].Fields)
		fields["type"] = "road_surface"
		features[i].Features = []FeatureFields{fields}
		rings, err := sourceRuntime.Coordinates.ToLocalSurface(features[i])
		if err != nil {
			return nil, fmt.Errorf("road surface geohash slices: %w", err)
		}
		sourceMeshes[i], err = sourceRuntime.Meshes.BuildRoadSurfaceMeshes(features[i], rings)
		if err != nil {
			return nil, fmt.Errorf("road %d: %v", i, err)
		}

		if time.Since(lastUpdate) >= 500*time.Millisecond || i+1 == len(features) {
			log.Printf("Features Progress: %d/%d (%.1f%%)", i+1, len(features), float64(i+1)*100/float64(len(features)))
			lastUpdate = time.Now()
		}
	}
	result, err := writeRoadGeohashSlices(builder, features, sourceMeshes, opt, precision, len(centerlines.Features), "surface.glb")
	if err != nil {
		return nil, err
	}
	result.RoadCount = len(roads.Features)
	return result, nil
}

// Clip source meshes and write GLBs using a shared source frame for all leaves.
func writeRoadGeohashSlices(builder *RoadTileBuilder, features []SurfaceFeature, sourceMeshes [][]common.RoadSurfaceMesh,
	opt RoadSurfaceGeohashOptions, precision, centerlineCount int, glbName string,
) (*RoadSurfaceGeohashResult, error) {
	base, region := builder.ctx.BasePoint, builder.ctx.Region
	result := &RoadSurfaceGeohashResult{}
	var originalArea float64
	for _, meshes := range sourceMeshes {
		for _, mesh := range meshes {
			originalArea += roadSliceMeshArea(mesh)
		}
	}
	lastUpdate := time.Now()
	if originalArea <= 0 {
		return nil, fmt.Errorf("source road mesh is empty")
	}
	indexStarted := time.Now()
	meshIndex, err := newRoadMeshIndex(sourceMeshes)
	if err != nil {
		return nil, fmt.Errorf("index road meshes: %w", err)
	}
	log.Infof("Road mesh index: meshes=%d buildTime=%s", len(meshIndex.items), time.Since(indexStarted))
	hashes, err := roadSliceTargetGeohashes(region, precision, opt.Geohashes)
	if err != nil {
		return nil, err
	}
	frame, err := aabb.NewENUFrame(base[0], base[1], base[2])
	if err != nil {
		return nil, fmt.Errorf("road geohash slices: %w", err)
	}
	outDir := opt.OutputDir
	if err := os.MkdirAll(outDir, 0755); err != nil {
		return nil, fmt.Errorf("road geohash slices: %w", err)
	}
	root := tilesetJSON{Asset: tilesetAsset{Version: "1.1"}, GeometricError: 100, Root: tilesetRoot{Refine: "ADD", GeometricError: 100}}
	transform := cesium.GenerateTransformMatrixUP(base[0], base[1], base[2], 0)
	root.Root.Transform = append([]float64(nil), transform[:]...)
	hashStarted := time.Now()
	var candidateMeshes int64
	var outputMin, outputMax [3]float64
	haveBounds := false
	clippedArea := 0.0
	tileCount := 0
	splitRoad := false
	roadTileCounts := make([]int, len(features))
	for hi, hash := range hashes {
		// Count all completed cells, including empty cells skipped by the index.
		if hi > 0 && time.Since(lastUpdate) >= 500*time.Millisecond {
			log.Infof("Hashes Progress: %d/%d (%.1f%%)", hi, len(hashes), float64(hi)*100/float64(len(hashes)))
			lastUpdate = time.Now()
		}
		box := geohash.BoundingBox(hash)
		boundary := roadSliceProjectedBoundary(frame, box, base[2])
		candidates := meshIndex.query(boundary)
		candidateMeshes += int64(len(candidates))
		if len(candidates) == 0 {
			continue
		}
		var localMin, localMax [3]float64
		haveLocalBounds := false
		doc := gltf.NewDocument()
		tileRuntime, err := builder.newRuntime(doc)
		if err != nil {
			return nil, fmt.Errorf("road geohash slices: %w", err)
		}
		primitives := []*gltf.Primitive{}
		for candidate := 0; candidate < len(candidates); {
			i := candidates[candidate].feature
			clipped := []common.RoadSurfaceMesh{}
			for candidate < len(candidates) && candidates[candidate].feature == i {
				ref := candidates[candidate]
				candidate++
				mesh := sourceMeshes[i][ref.mesh]
				cut, err := common.ClipRoadSurfaceMesh(mesh, boundary)
				if err != nil {
					return nil, fmt.Errorf("road geohash slices: %w", err)
				}
				if len(cut.Indices) == 0 {
					continue
				}
				if err = roadSliceCheckInside(cut, boundary); err != nil {
					return nil, err
				}
				clippedArea += roadSliceMeshArea(cut)
				for _, point := range cut.Positions {
					for axis := 0; axis < 3; axis++ {
						value := float64(point[axis])
						if !haveLocalBounds || value < localMin[axis] {
							localMin[axis] = value
						}
						if !haveLocalBounds || value > localMax[axis] {
							localMax[axis] = value
						}
					}
					haveLocalBounds = true
				}
				clipped = append(clipped, cut)
			}
			if len(clipped) == 0 {
				continue
			}
			roadTileCounts[i]++
			if roadTileCounts[i] > 1 {
				splitRoad = true
			}
			prs, err := tileRuntime.Meshes.WriteRoadSurfaceMeshes(features[i], clipped)
			if err != nil {
				return nil, fmt.Errorf("road geohash slices: %w", err)
			}
			primitives = append(primitives, prs...)
		}
		if len(primitives) == 0 {
			continue
		}
		if err := tileRuntime.Metadata.Finalize(); err != nil {
			return nil, fmt.Errorf("road geohash slices: %w", err)
		}
		primitives, err = mergePrimitivesByBatch(doc, primitives)
		if err != nil {
			return nil, fmt.Errorf("road geohash slices: %w", err)
		}
		appendPrimitivesAsMesh(doc, primitives)
		if err := CompactDocument(doc); err != nil {
			return nil, fmt.Errorf("road geohash slices: %w", err)
		}
		if len(doc.Meshes) == 0 || doc.Extensions["EXT_structural_metadata"] == nil {
			return nil, fmt.Errorf("missing geometry or feature metadata")
		}
		var buffer bytes.Buffer
		encoder := gltf.NewEncoder(&buffer)
		encoder.AsBinary = true
		if err := encoder.Encode(doc); err != nil {
			return nil, fmt.Errorf("road geohash slices: %w", err)
		}
		tileDir := filepath.Join(outDir, "tiles", hash)
		if err := os.MkdirAll(tileDir, 0755); err != nil {
			return nil, fmt.Errorf("road geohash slices: %w", err)
		}
		glbPath := filepath.Join(tileDir, glbName)
		if err := os.WriteFile(glbPath, buffer.Bytes(), 0644); err != nil {
			return nil, fmt.Errorf("road geohash slices: %w", err)
		}
		// Bounds come from the exact vertices written above; no GLB decode/readback is needed.
		b := buildTilesetBox(localMin, localMax, TilesetBuildOptions{PaddingX: 5, PaddingZ: 5, PaddingY: 2, MinPaddingXZ: 12, MinPaddingY: 6, PaddingRatioXZ: .03, PaddingRatioY: .2})
		root.Root.Children = append(root.Root.Children, tilesetRoot{BoundingVolume: tilesetBoundingVolume{Box: b}, Refine: "ADD", Content: &tilesetContent{URI: "tiles/" + hash + "/" + glbName}})
		for axis := 0; axis < 3; axis++ {
			lo, hi := b[axis]-b[3+axis*4], b[axis]+b[3+axis*4]
			if !haveBounds || lo < outputMin[axis] {
				outputMin[axis] = lo
			}
			if !haveBounds || hi > outputMax[axis] {
				outputMax[axis] = hi
			}
		}
		haveBounds = true
		tileCount++
		tile := RoadSurfaceGeohashTile{Geohash: hash, GLBPath: glbPath, PrimitiveCount: len(primitives), GLBBytes: buffer.Len()}
		copy(tile.Box[:], b)
		copy(tile.Transform[:], root.Root.Transform)
		result.Tiles = append(result.Tiles, tile)
	}
	if len(hashes) > 0 {
		log.Infof("Hashes Progress: %d/%d (100.0%%)", len(hashes), len(hashes))
	}
	log.Infof("Road slice candidates: %d/%d mesh-cell pairs; hashStageTime=%s", candidateMeshes, int64(len(meshIndex.items))*int64(len(hashes)), time.Since(hashStarted))
	if tileCount == 0 && !opt.ModelsOnly {
		return nil, fmt.Errorf("no nonempty road tiles generated")
	}
	// The projected cells must partition the source mesh without area loss/overlap.
	if opt.Geohashes == nil && math.Abs(clippedArea-originalArea)/originalArea > 1e-5 {
		return nil, fmt.Errorf("area mismatch: source=%f sliced=%f", originalArea, clippedArea)
	}
	result.RoadCount, result.CenterlineCount = len(features), centerlineCount
	result.SourceArea, result.SlicedArea, result.SplitRoad = originalArea, clippedArea, splitRoad
	if opt.ModelsOnly {
		return result, nil
	}
	b := make([]float64, 12)
	for i := 0; i < 3; i++ {
		b[i] = (outputMin[i] + outputMax[i]) / 2
		b[3+i*4] = (outputMax[i] - outputMin[i]) / 2
	}
	root.Root.BoundingVolume.Box = b
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("road geohash slices: %w", err)
	}
	path := filepath.Join(outDir, "tileset.json")
	if err := os.WriteFile(path, data, 0644); err != nil {
		return nil, fmt.Errorf("road geohash slices: %w", err)
	}
	result.TilesetPath = path
	result.SplitRoad = splitRoad
	return result, nil
}

func roadSliceGeohashes(region [6]float64, precision int) []string {
	cell := geohash.BoundingBox(geohash.EncodeWithPrecision((region[1]+region[3])/2, (region[0]+region[2])/2, uint(precision)))
	dx, dy := cell.MaxLng-cell.MinLng, cell.MaxLat-cell.MinLat
	// Include one neighboring row/column: projection and mesh interpolation can
	// move extreme vertices slightly outside the input geographic bounding box.
	startX := math.Floor((region[0]+180)/dx)*dx - 180 - dx
	startY := math.Floor((region[1]+90)/dy)*dy - 90 - dy
	seen := map[string]bool{}
	for y := startY; y <= region[3]+dy; y += dy {
		for x := startX; x <= region[2]+dx; x += dx {
			seen[geohash.EncodeWithPrecision(y+dy/2, x+dx/2, uint(precision))] = true
		}
	}
	out := make([]string, 0, len(seen))
	for hash := range seen {
		out = append(out, hash)
	}
	sort.Strings(out)
	return out
}
func roadSliceProjectedBoundary(frame *aabb.ENUFrame, box geohash.Box, height float64) [][2]float64 {
	corners := [][2]float64{{box.MinLng, box.MinLat}, {box.MaxLng, box.MinLat}, {box.MaxLng, box.MaxLat}, {box.MinLng, box.MaxLat}}
	out := make([][2]float64, 4)
	for i, p := range corners {
		v := frame.Offset(p[0], p[1], height)
		out[i] = [2]float64{v[0], v[1]}
	}
	return out
}
func roadSliceMeshArea(mesh common.RoadSurfaceMesh) float64 {
	area := 0.0
	for i := 0; i < len(mesh.Indices); i += 3 {
		a, b, c := mesh.Positions[mesh.Indices[i]], mesh.Positions[mesh.Indices[i+1]], mesh.Positions[mesh.Indices[i+2]]
		area += math.Abs((float64(b[0])-float64(a[0]))*(float64(c[2])-float64(a[2]))-(float64(b[2])-float64(a[2]))*(float64(c[0])-float64(a[0]))) / 2
	}
	return area
}
func roadSliceCheckInside(mesh common.RoadSurfaceMesh, boundary [][2]float64) error {
	area := 0.0
	for i, a := range boundary {
		b := boundary[(i+1)%len(boundary)]
		area += a[0]*b[1] - b[0]*a[1]
	}
	sign := 1.0
	if area < 0 {
		sign = -1
	}
	for _, p := range mesh.Positions {
		for i, a := range boundary {
			b := boundary[(i+1)%len(boundary)]
			dx, dz := b[0]-a[0], b[1]-a[1]
			distance := sign * (dx*(float64(p[2])-a[1]) - dz*(float64(p[0])-a[0])) / math.Hypot(dx, dz)
			if distance < -0.005 {
				return fmt.Errorf("clipped vertex outside tile: %v distance=%f", p, distance)
			}
		}
	}
	return nil
}

// ParseRoadSurfaceBound accepts WGS84 degrees in west,south,east,north order.
func ParseRoadSurfaceBound(value string) ([4]float64, error) {
	var bound [4]float64
	parts := strings.Split(value, ",")
	if len(parts) != 4 {
		return bound, fmt.Errorf("expected west,south,east,north")
	}
	for i, part := range parts {
		number, err := strconv.ParseFloat(strings.TrimSpace(part), 64)
		if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
			return bound, fmt.Errorf("coordinate %d must be finite", i+1)
		}
		bound[i] = number
	}
	if bound[0] < -180 || bound[2] > 180 || bound[1] < -90 || bound[3] > 90 || bound[0] >= bound[2] || bound[1] >= bound[3] {
		return bound, fmt.Errorf("require -180 <= west < east <= 180 and -90 <= south < north <= 90")
	}
	return bound, nil
}

// FilterRoadSurfaceInputBound keeps entire features, never clipped fragments.
// Boundary contact is included; holes and all multipart components must fit.
func FilterRoadSurfaceInputBound(fc *geojson.FeatureCollection, bound [4]float64) *geojson.FeatureCollection {
	if fc == nil {
		return &geojson.FeatureCollection{}
	}
	filtered := *fc
	filtered.Features = nil
	for _, feature := range fc.Features {
		if feature != nil && roadSliceGeometryInsideBound(feature.Geometry, bound) {
			filtered.Features = append(filtered.Features, feature)
		}
	}
	return &filtered
}

func roadSliceGeometryInsideBound(g geom.T, bound [4]float64) bool {
	if g == nil {
		return false
	}
	if collection, ok := g.(*geom.GeometryCollection); ok {
		if collection.NumGeoms() == 0 {
			return false
		}
		for i := 0; i < collection.NumGeoms(); i++ {
			if !roadSliceGeometryInsideBound(collection.Geom(i), bound) {
				return false
			}
		}
		return true
	}
	flat, stride := g.FlatCoords(), g.Stride()
	if stride < 2 || len(flat) == 0 || len(flat)%stride != 0 {
		return false
	}
	for i := 0; i < len(flat); i += stride {
		x, y := flat[i], flat[i+1]
		if math.IsNaN(x) || math.IsNaN(y) || math.IsInf(x, 0) || math.IsInf(y, 0) || x < bound[0] || x > bound[2] || y < bound[1] || y > bound[3] {
			return false
		}
	}
	return true
}
