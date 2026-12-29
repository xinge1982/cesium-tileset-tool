package road

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/qmuntal/gltf"
	"github.com/qmuntal/gltf/modeler"
	"github.com/twpayne/go-geom"
	"github.com/twpayne/go-geom/encoding/geojson"
)

func TestRoadSideWallAntiGlareBoardGeohashSlices(t *testing.T) {
	dir := t.TempDir()
	templatePath := filepath.Join(dir, "anti-glare-board.glb")
	writeAntiGlareFixtureTemplate(t, templatePath)

	fc := &geojson.FeatureCollection{
		Features: []*geojson.Feature{
			{
				Geometry: geom.NewLineString(geom.XYZ).MustSetCoords([]geom.Coord{
					{116.1000, 30.8000, 10},
					{116.1001, 30.8000, 10},
				}),
				Properties: map[string]any{"id": 1101, "bxdl": "11"},
			},
		},
	}

	opt := RoadModelOptions{
		BuildType:          BuildTypeRoadSideWall,
		OutputDir:          filepath.Join(dir, "tileset"),
		Precision:          6,
		WaveSubtypeField:   "bxdl",
		WaveSubtypeMapping: map[string]string{"11": "anti_glare_board"},
		AntiGlareTemplates: map[string]AntiGlareTemplateOptions{
			"anti_glare_board": {
				ModelPath:   templatePath,
				Spacing:     2.0,
				StartOffset: 0.5,
				YawDeg:      15,
			},
		},
	}

	features, err := BarrierWaveFeaturesFromGeoJSON(fc, opt)
	if err != nil {
		t.Fatalf("convert anti_glare_board feature: %v", err)
	}
	if len(features) != 1 {
		t.Fatalf("expected 1 feature, got %d", len(features))
	}
	if got := features[0].Fields["model_path"]; got != templatePath {
		t.Fatalf("model_path = %v, want %s", got, templatePath)
	}
	if got := features[0].Fields["spacing"]; got != float32(2.0) {
		t.Fatalf("spacing = %v, want 2.0", got)
	}
	if got := features[0].Fields["startoffset"]; got != float32(0.5) {
		t.Fatalf("startoffset = %v, want 0.5", got)
	}
	if got := features[0].Fields["yaw_deg"]; got != float32(15) {
		t.Fatalf("yaw_deg = %v, want 15", got)
	}

	result, err := BuildRoadModelSlices(context.Background(), RoadModelInput{Features: fc}, opt)
	if err != nil {
		t.Fatalf("build anti_glare_board slices: %v", err)
	}
	if result.SourceInstances == 0 || len(result.Tiles) == 0 {
		t.Fatalf("expected instanced anti-glare tiles, got tiles=%d instances=%d", len(result.Tiles), result.SourceInstances)
	}
	for _, tile := range result.Tiles {
		doc, err := gltf.Open(tile.GLBPath)
		if err != nil {
			t.Fatalf("open %s: %v", tile.GLBPath, err)
		}
		found := false
		for _, node := range doc.Nodes {
			if node.Name == "anti-glare-board" {
				found = true
			}
		}
		if !found {
			t.Fatalf("tile %s missing anti-glare-board instanced node", tile.GLBPath)
		}
	}
}

func TestRoadSideWallAntiGlareBoardValidationAndOverrides(t *testing.T) {
	fc := &geojson.FeatureCollection{
		Features: []*geojson.Feature{
			{
				Geometry: geom.NewLineString(geom.XYZ).MustSetCoords([]geom.Coord{
					{116.1000, 30.8000, 10},
					{116.1001, 30.8000, 10},
				}),
				Properties: map[string]any{"id": 1102, "bxdl": "11", "spacing": 3.0, "startoffset": 0.25, "yaw_offset": -30.0},
			},
		},
	}

	baseOpt := RoadModelOptions{
		WaveSubtypeField:   "bxdl",
		WaveSubtypeMapping: map[string]string{"11": "anti_glare_board"},
	}
	if _, err := BarrierWaveFeaturesFromGeoJSON(fc, baseOpt); err == nil {
		t.Fatal("expected error when antiGlareTemplates.anti_glare_board is missing")
	}

	baseOpt.AntiGlareTemplates = map[string]AntiGlareTemplateOptions{
		"anti_glare_board": {ModelPath: "anti-glare.glb", Spacing: -1},
	}
	if err := ValidateAntiGlareTemplates(baseOpt); err == nil {
		t.Fatal("expected error for negative spacing")
	}

	baseOpt.AntiGlareTemplates = map[string]AntiGlareTemplateOptions{
		"anti_glare_board": {ModelPath: "anti-glare.glb", YawDeg: float32(math.NaN())},
	}
	if err := ValidateAntiGlareTemplates(baseOpt); err == nil {
		t.Fatal("expected error for NaN yawDeg")
	}

	baseOpt.AntiGlareTemplates = map[string]AntiGlareTemplateOptions{
		"anti_glare_board": {ModelPath: "anti-glare.glb", Spacing: 1.5, StartOffset: 0.75, YawDeg: 45},
	}
	features, err := BarrierWaveFeaturesFromGeoJSON(fc, baseOpt)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := features[0].Fields["spacing"]; got != 3.0 {
		t.Fatalf("feature spacing should take precedence, got %v", got)
	}
	if got := features[0].Fields["startoffset"]; got != 0.25 {
		t.Fatalf("feature startoffset should take precedence, got %v", got)
	}
	if got := features[0].Fields["yaw_offset"]; got != -30.0 {
		t.Fatalf("feature yaw_offset should take precedence, got %v", got)
	}
}

func writeAntiGlareFixtureTemplate(t *testing.T, filename string) {
	t.Helper()
	doc := gltf.NewDocument()
	positions := [][3]float32{
		{-0.05, 0.0, -0.1},
		{0.05, 0.0, -0.1},
		{0.05, 0.9, -0.1},
		{-0.05, 0.9, -0.1},
	}
	indices := []uint16{0, 1, 2, 0, 2, 3}
	posIdx := modeler.WritePosition(doc, positions)
	indIdx := modeler.WriteIndices(doc, indices)
	doc.Meshes = []*gltf.Mesh{{
		Name: "anti_glare_fixture",
		Primitives: []*gltf.Primitive{{
			Indices:    gltf.Index(indIdx),
			Attributes: gltf.PrimitiveAttributes{gltf.POSITION: posIdx},
		}},
	}}
	doc.Nodes = []*gltf.Node{{Name: "anti_glare_fixture", Mesh: gltf.Index(0)}}
	doc.Scenes = []*gltf.Scene{{Nodes: []int{0}}}
	doc.Scene = gltf.Index(0)
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := gltf.SaveBinary(doc, filename); err != nil {
		t.Fatal(err)
	}
}
