package road

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"cesium-tileset-tool/cesium"
	"cesium-tileset-tool/map3d/road/common"
	"cesium-tileset-tool/mapmodel/aabb"

	"github.com/mmcloughlin/geohash"
	"github.com/qmuntal/gltf"
)

func TestRoadMarkingGeohashSlices(t *testing.T) {
	precision := 6
	if value := os.Getenv("MAP3D_TEST_GEOHASH_PRECISION"); value != "" {
		var err error
		precision, err = strconv.Atoi(value)
		if err != nil {
			t.Fatal(err)
		}
	}
	surfacePath := os.Getenv("MAP3D_TEST_ROAD_SURFACE_FILE")
	if surfacePath == "" {
		surfacePath = filepath.Join("test", "road_face_wgs84.geojson")
	}
	markingPath := os.Getenv("MAP3D_TEST_ROAD_MARKING_FILE")
	usingBundledMarkings := markingPath == ""
	if usingBundledMarkings {
		markingPath = filepath.Join("test", "road_line.geojson")
	}
	roads := readFeatureCollectionForTest(t, surfacePath)
	markings := readFeatureCollectionForTest(t, markingPath)
	bound := os.Getenv("MAP3D_TEST_BOUND")
	if bound != "" {
		bounds, err := ParseRoadSurfaceBound(bound)
		if err != nil {
			t.Fatal(err)
		}
		// Keep the road faces available for elevation projection, including crossing roads.
		markings = FilterRoadSurfaceInputBound(markings, bounds)
	}
	if len(markings.Features) == 0 {
		t.Fatal("no complete marking features in the input range")
	}
	markings = enrichLineRoadIDsForTest(t, markings, roads)
	base, region, err := calcTileContextFromFeatureCollection(markings)
	if err != nil {
		t.Fatal(err)
	}
	hashes, err := roadSliceTargetGeohashes(region, precision, nil)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := aabb.NewENUFrame(base[0], base[1], base[2])
	if err != nil {
		t.Fatal(err)
	}
	builder, err := NewRoadTileBuilder(TileContext{
		TileID: "road-marking-geohash-source", Region: region, BasePoint: base, SRID: 4326, UseENU: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	features := buildRoadMarkingFeaturesForTest(markings)
	sourceMeshes, sourceArea := buildRoadMarkingSourceMeshes(t, builder, RoadSurfaceFeaturesFromGeoJSON(roads, ""), features)
	meshIndex, err := newRoadMeshIndex(sourceMeshes)
	if err != nil {
		t.Fatal(err)
	}
	outDir := os.Getenv("MAP3D_TEST_OUTPUT_DIR")
	if outDir == "" {
		outDir = t.TempDir()
	}
	outDir = filepath.Join(outDir, "roadmarking-geohash")
	transform := cesium.GenerateTransformMatrixUP(base[0], base[1], base[2], 0)
	tileset := tilesetJSON{
		Asset: tilesetAsset{Version: "1.1"}, GeometricError: 100,
		Root: tilesetRoot{Refine: "ADD", GeometricError: 100, Transform: transform[:]},
	}
	rootBounds := aabb.NewEmptyBox()
	padding := TilesetBuildOptions{PaddingX: 0.01, PaddingY: 0.01, PaddingZ: 0.01}
	firstTileByFeature := make([]string, len(features))
	splitMarking := false
	var slicedArea float64
	var totalGLBBytes int64
	for _, hash := range hashes {
		boundary := roadSliceProjectedBoundary(frame, geohash.BoundingBox(hash), base[2])
		candidates := meshIndex.query(boundary)
		if len(candidates) == 0 {
			continue
		}
		doc := gltf.NewDocument()
		runtime, err := builder.newRuntime(doc)
		if err != nil {
			t.Fatal(err)
		}
		var primitives []*gltf.Primitive
		tileBounds := aabb.NewEmptyBox()
		for _, ref := range candidates {
			cut, err := common.ClipRoadSurfaceMesh(sourceMeshes[ref.feature][ref.mesh], boundary)
			if err != nil {
				t.Fatalf("geohash %s: %v", hash, err)
			}
			if len(cut.Indices) == 0 {
				continue
			}
			if err := roadSliceCheckInside(cut, boundary); err != nil {
				t.Fatalf("geohash %s: %v", hash, err)
			}
			if firstTile := firstTileByFeature[ref.feature]; firstTile == "" {
				firstTileByFeature[ref.feature] = hash
			} else if firstTile != hash {
				splitMarking = true
			}
			slicedArea += roadSliceMeshArea(cut)
			for _, p := range cut.Positions {
				tileBounds.Expand([3]float64{float64(p[0]), float64(p[1]), float64(p[2])})
			}
			feature := features[ref.feature]
			written, err := runtime.Meshes.WriteRoadSurfaceMeshes(SurfaceFeature{
				FeatureInput: feature.FeatureInput, Material: feature.Material,
			}, []common.RoadSurfaceMesh{cut})
			if err != nil {
				t.Fatal(err)
			}
			primitives = append(primitives, written...)
		}
		if len(primitives) == 0 {
			continue
		}
		if err := runtime.Metadata.Finalize(); err != nil {
			t.Fatal(err)
		}
		primitives, err = mergePrimitivesByBatch(doc, primitives)
		if err != nil {
			t.Fatal(err)
		}
		appendPrimitivesAsMesh(doc, primitives)
		if err := CompactDocument(doc); err != nil {
			t.Fatal(err)
		}
		uri := "tiles/" + hash + "/marking.glb"
		path := filepath.Join(outDir, filepath.FromSlash(uri))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := gltf.SaveBinary(doc, path); err != nil {
			t.Fatal(err)
		}
		stat, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		totalGLBBytes += stat.Size()
		rootBounds.Expand(tileBounds.Min)
		rootBounds.Expand(tileBounds.Max)
		tileset.Root.Children = append(tileset.Root.Children, tilesetRoot{
			BoundingVolume: tilesetBoundingVolume{Box: buildTilesetBox(tileBounds.Min, tileBounds.Max, padding)},
			Content:        &tilesetContent{URI: uri},
		})
	}
	if len(tileset.Root.Children) == 0 {
		t.Fatal("no nonempty marking tiles generated")
	}
	if usingBundledMarkings && bound == "" && precision == 6 && !splitMarking {
		t.Fatal("expected a marking to span multiple tiles")
	}
	// Thin strips can pick up small area differences when clipped vertices round to float32.
	if sourceArea <= 0 || math.Abs(sourceArea-slicedArea)/sourceArea > 1e-4 {
		t.Fatalf("marking area changed: source=%.6f sliced=%.6f", sourceArea, slicedArea)
	}
	tileset.Root.BoundingVolume.Box = buildTilesetBox(rootBounds.Min, rootBounds.Max, padding)
	data, err := json.MarshalIndent(tileset, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(outDir, "tileset.json")
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	for _, tile := range tileset.Root.Children {
		doc, err := gltf.Open(filepath.Join(outDir, filepath.FromSlash(tile.Content.URI)))
		if err != nil {
			t.Fatal(err)
		}
		if len(doc.Meshes) == 0 || doc.Extensions["EXT_structural_metadata"] == nil {
			t.Fatalf("%s: missing marking geometry or metadata", tile.Content.URI)
		}
		for _, mesh := range doc.Meshes {
			for _, primitive := range mesh.Primitives {
				positions := primitive.Attributes[gltf.POSITION]
				featureIDs, ok := primitive.Attributes["_FEATURE_ID_0"]
				if !ok || primitive.Extensions["EXT_mesh_features"] == nil || doc.Accessors[featureIDs].Count != doc.Accessors[positions].Count {
					t.Fatalf("%s: missing marking feature IDs", tile.Content.URI)
				}
			}
		}
		assertRoadGLBInsideTileBox(t, doc, tile.BoundingVolume.Box)
		assertRoadGLBInsideTileBox(t, doc, tileset.Root.BoundingVolume.Box)
	}
	t.Logf("markings=%d tiles=%d source_area=%.3f sliced_area=%.3f glb_bytes=%d tileset=%s",
		len(features), len(tileset.Root.Children), sourceArea, slicedArea, totalGLBBytes, path)
}

// Build complete markings before clipping so dashed lines keep their phase across cells.
func buildRoadMarkingSourceMeshes(t *testing.T, builder *RoadTileBuilder, roads []SurfaceFeature, features []LineFeature) ([][]common.RoadSurfaceMesh, float64) {
	t.Helper()
	doc := gltf.NewDocument()
	runtime, err := builder.newRuntime(doc)
	if err != nil {
		t.Fatal(err)
	}
	for _, road := range roads {
		rings, err := runtime.Coordinates.ToLocalSurface(road)
		if err != nil {
			t.Fatal(err)
		}
		meshes, err := runtime.Meshes.BuildRoadSurfaceMeshes(road, rings)
		if err != nil {
			t.Fatal(err)
		}
		for _, mesh := range meshes {
			runtime.Projector.AddRoadSurface(featureFieldInt64(road.Fields, "road_id"), mesh.Positions, mesh.Indices)
		}
	}
	plugin, ok := builder.registry.Line(BuildTypeRoadMarking)
	if !ok {
		t.Fatal("road_marking plugin is not registered")
	}
	meshes := make([][]common.RoadSurfaceMesh, len(features))
	var area float64
	for i, feature := range features {
		primitives, err := plugin.BuildLine(runtime, feature)
		if err != nil {
			t.Fatalf("marking %d: %v", i, err)
		}
		for _, primitive := range primitives {
			batch, _, ok, err := readPrimitiveIntoBatch(doc, primitive)
			if err != nil || !ok {
				t.Fatalf("marking %d: invalid primitive: %v", i, err)
			}
			mesh := common.RoadSurfaceMesh{Positions: batch.pos, Normals: batch.normals, UVs: batch.uv, Indices: batch.indices}
			if err := mesh.Validate(); err != nil {
				t.Fatal(err)
			}
			area += roadSliceMeshArea(mesh)
			meshes[i] = append(meshes[i], mesh)
		}
	}
	return meshes, area
}
