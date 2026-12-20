package road

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/mmcloughlin/geohash"
	"github.com/qmuntal/gltf"
	"github.com/twpayne/go-geom"
	"github.com/twpayne/go-geom/encoding/geojson"
)

func TestBarrierSweepGeohashSlices(t *testing.T) {
	west := geohash.EncodeWithPrecision(31, 121, 6)
	box := geohash.BoundingBox(west)
	x, y := box.MaxLng, (box.MinLat+box.MaxLat)/2
	east := geohash.EncodeWithPrecision(y, x+.00004, 6)
	profiles := map[string]BarrierSweepProfile{
		"road_curb": {Width: .18, Height: .20}, "concrete_wall": {Width: .35, Height: 1.10},
	}
	input := &geojson.FeatureCollection{}
	for i, code := range []int{1, 5} {
		lat := y + float64(i)*.00008
		line := geom.NewLineString(geom.XYZ).MustSetCoords([]geom.Coord{
			{x - .0001, lat, 10}, {x - .00004, lat + .00002, 10.1}, {x + .0001, lat, 10.2},
		})
		input.Features = append(input.Features, &geojson.Feature{
			Geometry: line, Properties: map[string]any{"id": code, "bxdl": code, "direction": 2},
		})
	}
	features, err := BarrierWaveFeaturesFromGeoJSON(input, RoadModelOptions{
		WaveSubtypeField: "bxdl", WaveSubtypeMapping: map[string]string{"1": "road_curb", "5": "concrete_wall"},
		BarrierSweeps: profiles,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(features) != 2 {
		t.Fatalf("expected two swept types, got %d", len(features))
	}
	for i, kind := range []string{"road_curb", "concrete_wall"} {
		profile := profiles[kind]
		if features[i].Width != profile.Width || features[i].Height != profile.Height || features[i].BarrierTemplatePath != "" {
			t.Fatalf("unexpected sweep configuration for %s: %+v", kind, features[i])
		}
	}

	out := os.Getenv("MAP3D_TEST_OUTPUT_DIR")
	if out == "" {
		out = t.TempDir()
	}
	result, err := BuildBarrierWaveGeohashSlices(features, BarrierWaveGeohashOptions{
		OutputDir: filepath.Join(out, "barrier-sweep-geohash"), Precision: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Tiles) != 2 || result.SourceInstances != 0 || result.SlicedInstances != 0 ||
		result.SourceArea <= 0 || math.Abs(result.SlicedArea-result.SourceArea)/result.SourceArea > 1e-5 {
		t.Fatalf("unexpected swept output: %+v", result)
	}
	for _, tile := range result.Tiles {
		if tile.Geohash != west && tile.Geohash != east {
			t.Fatalf("unexpected leaf %q", tile.Geohash)
		}
		doc, err := gltf.Open(tile.GLBPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := waveNormalizeExtensions(doc); err != nil {
			t.Fatal(err)
		}
		if err := ValidateStructuralMetadataBufferViews(doc); err != nil {
			t.Fatal(err)
		}
		ids := make(map[uint32]bool)
		for _, mesh := range doc.Meshes {
			for _, primitive := range mesh.Primitives {
				batch, _, ok, err := readPrimitiveIntoBatch(doc, primitive)
				if err != nil || !ok || len(batch.featureIDs) != len(batch.pos) {
					t.Fatalf("%s: invalid swept primitive: %v", tile.Geohash, err)
				}
				for _, id := range batch.featureIDs {
					ids[id] = true
				}
			}
		}
		if len(ids) != 2 || !ids[0] || !ids[1] {
			t.Fatalf("%s: expected both swept features, got %v", tile.Geohash, ids)
		}
	}
	t.Logf("exported %s", result.TilesetPath)
}
