package traffic_feature

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cesium-tileset-tool/cesium"
	"cesium-tileset-tool/config"
	"cesium-tileset-tool/map3d/road"
	"github.com/mmcloughlin/geohash"
	"github.com/qmuntal/gltf"
	"github.com/twpayne/go-geom"
	"github.com/twpayne/go-geom/encoding/geojson"
)

// Dispatch road geometry by its configuration and preserve model source validation.
func TestRoadModelSourceClassification(t *testing.T) {
	legacyRoadTable := config.TilesetSourceConfig{ModelSource: "existing", Table: config.TableConfig{Name: "hdpsidewall"}}
	for _, source := range []config.TilesetSourceConfig{{}, {Table: legacyRoadTable.Table}, legacyRoadTable} {
		mode, err := ResolveModelSource(source)
		if err != nil || mode != ModelSourceExisting {
			t.Fatal(mode, err)
		}
		table := GeoTable{GeoTableNames: []string{"hdpsidewall"}, TilesetSources: map[string]config.TilesetSourceConfig{"hdpsidewall": source}}
		if sources, err := roadModelSources(table); err != nil || len(sources) != 0 {
			t.Fatalf("source without road settings selected for road generation: %v, %v", sources, err)
		}
	}
	generated := config.TilesetSourceConfig{ModelSource: "generated-road", Table: config.TableConfig{Name: "walls"}, Road: &config.GeneratedRoadConfig{BuildType: "barrier_wave"}}
	table := GeoTable{GeoTableNames: []string{"walls"}, TilesetSources: map[string]config.TilesetSourceConfig{"walls": generated}}
	for _, mode := range []string{"generated-road", ""} {
		generated.ModelSource = mode
		table.TilesetSources["walls"] = generated
		if sources, err := roadModelSources(table); err != nil || len(sources) != 1 || sources[0].Road != generated.Road {
			t.Fatalf("source with road settings and modelSource %q: %v, %v", mode, sources, err)
		}
	}
	table.GeoTableNames = append(table.GeoTableNames, "hdpsidewall")
	table.TilesetSources["hdpsidewall"] = legacyRoadTable
	if _, err := roadModelSources(table); err == nil || !strings.Contains(err.Error(), "separate configurations") {
		t.Fatalf("expected a mixed source configuration error, got %v", err)
	}
	for _, source := range []config.TilesetSourceConfig{{ModelSource: "generated-road"}, {ModelSource: "unknown"}, {ModelSource: "existing", Road: generated.Road}, {Road: &config.GeneratedRoadConfig{BuildType: "unsupported"}}} {
		if _, err := ResolveModelSource(source); err == nil {
			t.Fatal("accepted invalid classification")
		}
		table := GeoTable{GeoTableNames: []string{"walls"}, TilesetSources: map[string]config.TilesetSourceConfig{"walls": source}}
		if _, err := roadModelSources(table); err == nil {
			t.Fatalf("road source selection accepted invalid configuration: %+v", source)
		}
	}
	models, err := queryGeoHashModelData("", GeoTable{GeoTableNames: []string{"walls"}, TilesetSources: table.TilesetSources}, nil, "wx4g0e", "", projectBound{})
	if err != nil || len(models) != 0 {
		t.Fatal(models, err)
	}
}

// Bind filters consistently and count crossing geometries in all intersected cells.
func TestRoadFeatureAndPartitionQueries(t *testing.T) {
	source := config.TilesetSourceConfig{Table: config.TableConfig{Schema: "public", Name: "hdpsidewall", PrimaryKey: "fid", GeometryField: "shape"}, Road: &config.GeneratedRoadConfig{BuildType: "barrier_wave", FilterField: "bxdl", FilterValues: []string{"5", "7"}}}
	query, args, err := roadFeatureQuery(source.Table, source.Road, roadFeatureReadOptions{Bound: [4]float64{120, 30, 122, 32}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{`ST_Transform(t."shape",4326)`, `FROM "public"."hdpsidewall"`, `t."bxdl"::text IN ?`, `ORDER BY t."fid"`} {
		if !strings.Contains(query, part) {
			t.Fatal(query)
		}
	}
	if len(args) != 7 || args[0] != "shape" {
		t.Fatal(args)
	}
	query, _, err = roadFeatureQuery(config.TableConfig{Name: `walls"; DROP TABLE x; --`}, nil, roadFeatureReadOptions{Bound: [4]float64{120, 30, 122, 32}}, nil)
	if err != nil || !strings.Contains(query, `"walls""; DROP TABLE x; --"`) {
		t.Fatal(query, err)
	}
	if _, _, err = roadFeatureQuery(source.Table, &config.GeneratedRoadConfig{FilterField: "type"}, roadFeatureReadOptions{Bound: [4]float64{120, 30, 122, 32}}, nil); err == nil {
		t.Fatal("empty filter accepted")
	}
	source.Road.WaveSubtypeField = "rail_kind"
	source.Road.WaveSubtypeMapping = map[string]string{"a": "wave_two", "b": "wave_three"}
	query, args, err = roadPartitionCountQuery(GeoTable{PartitionTableName: "public.road_partitions"}, source, "wtw3", 5, projectBound{120, 30, 122, 32})
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{`FROM "public"."road_partitions" AS p`, `JOIN "public"."hdpsidewall" AS t`, `ST_DWithin(ST_Transform(t."shape",4326)::geography, p.bbox::geography, ?)`, `p.parent_hash = ?`, `t."bxdl"::text IN ?`, `t."rail_kind"::text IN ?`} {
		if !strings.Contains(query, part) {
			t.Fatal(query)
		}
	}
	if strings.Contains(query, "ST_GeoHash") || strings.Contains(query, "model like") || len(args) != 13 {
		t.Fatal(query, args)
	}
}

func TestPublishRoadModelDirectoriesRestoresPreviousBuild(t *testing.T) {
	dir := t.TempDir()
	stage := filepath.Join(dir, ".road-build-test")
	previous := filepath.Join(dir, "source-0", "previous.glb")
	conflict := filepath.Join(dir, "source-1")
	for _, name := range []string{filepath.Dir(previous), filepath.Join(stage, "source-0"), filepath.Join(stage, "source-1")} {
		if err := os.MkdirAll(name, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{previous, conflict} {
		if err := os.WriteFile(file, []byte("keep"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := publishRoadModelDirectories(dir, stage); err == nil {
		t.Fatal("expected publishing to fail when a regular file occupies a destination")
	}
	for _, file := range []string{previous, conflict} {
		if data, err := os.ReadFile(file); err != nil || string(data) != "keep" {
			t.Fatalf("expected %s to be retained: %s, %v", file, data, err)
		}
	}
}

// Use adaptive database leaves directly, including geometries crossing both cells.
// Emit no source tileset JSON and preserve instancing and feature metadata in the GLBs.
func TestGenerateRoadSourcesForDatabaseLeaves(t *testing.T) {
	coarse := geohash.EncodeWithPrecision(31, 121, 6)
	box := geohash.BoundingBox(coarse)
	x, y := box.MaxLng, box.MinLat+(box.MaxLat-box.MinLat)*.37
	fine := geohash.EncodeWithPrecision(y, x+.00005, 7)
	leaves := []*GeoHashTile{{Geohash: coarse, Level: 6}, {Geohash: fine, Level: 7}}
	surfaces := &geojson.FeatureCollection{Features: []*geojson.Feature{{Geometry: geom.NewPolygon(geom.XYZ).MustSetCoords([][]geom.Coord{{{x - .0001, y - .00001, 10}, {x + .0001, y - .00001, 10}, {x + .0001, y + .00001, 10}, {x - .0001, y + .00001, 10}, {x - .0001, y - .00001, 10}}}), Properties: map[string]any{"id": "surface-1", "hroad_id": json.Number("9007199254740993")}}}}
	walls := &geojson.FeatureCollection{Features: []*geojson.Feature{{Geometry: geom.NewLineString(geom.XYZ).MustSetCoords([]geom.Coord{{x - .00015, y, 10}, {x + .00015, y, 10}}), Properties: map[string]any{"id": "rail-1", "direction": json.Number("2"), "bxdl": 5}}}}
	sources := map[string]config.TilesetSourceConfig{
		"surface": {ID: "surface", Table: config.TableConfig{Name: "surface"}, Road: &config.GeneratedRoadConfig{BuildType: "road_surface", Precision: 4, BatchSize: 2, CenterlineTable: &config.TableConfig{Name: "centers", PrimaryKey: "hroad_id"}}},
		"walls":   {ID: "walls", Table: config.TableConfig{Name: "walls"}, Road: &config.GeneratedRoadConfig{BuildType: "barrier_wave", Precision: 4, WaveSubtype: "wave_two"}},
	}
	table := GeoTable{GeoTableNames: []string{"surface", "walls"}, TilesetSources: sources}
	reads := map[string]int{}
	load := func(_ context.Context, table config.TableConfig, _ *config.GeneratedRoadConfig, readOptions roadFeatureReadOptions) (*geojson.FeatureCollection, error) {
		expectedSize := defaultRoadFeatureBatchSize
		if table.Name == "surface" || table.Name == "centers" {
			expectedSize = 2
		}
		if readOptions.Bound != [4]float64{120, 30, 122, 32} || readOptions.BatchSize != expectedSize {
			t.Fatal("missing bounded batch options", table.Name, readOptions)
		}
		reads[table.Name]++
		if table.Name == "centers" {
			return &geojson.FeatureCollection{}, nil
		}
		if table.Name == "surface" {
			return surfaces, nil
		}
		return walls, nil
	}
	dir := t.TempDir()
	staleModels := []string{
		"road-models/run-old/source-0/tiles/wtw111/surface.glb",
		"source-0/tiles/wtw111/surface.glb",
		"source-5/tiles/wtw111/barrier.glb",
	}
	unrelated := "source-assets/keep.glb"
	for _, name := range append(staleModels, unrelated) {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("previous output"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	nodes, outputs, err := generateRoadSourceModels(context.Background(), table, leaves, dir, "120,30,122,32", nil, load)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 || len(outputs) != 2 || reads["surface"] != 1 || reads["walls"] != 1 || reads["centers"] != 1 {
		t.Fatal(nodes, outputs, reads)
	}
	for _, name := range staleModels {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(name))); !os.IsNotExist(err) {
			t.Fatalf("previous build file still present: %s (%v)", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(unrelated))); err != nil {
		t.Fatal(err)
	}
	root := &TileNode{Refine: "ADD"}
	for _, leaf := range leaves {
		node := nodes[leaf.Geohash]
		if node == nil || node.Level != leaf.Level || len(node.Children) != 2 {
			t.Fatal("ignored database depth", node)
		}
		root.Children = append(root.Children, node)
	}
	refreshGeoHashTileBound(root, 1)
	if root.Transform != nil || math.Abs(root.BoundingVolume.Box[0]) < 1e6 {
		t.Fatal("root is not in world space")
	}
	for _, node := range root.Children {
		for _, child := range node.Children {
			world := roadWorldBox(child.BoundingVolume.Box, *child.Transform)
			for _, corner := range cesium.Box12ToOBB(world).Corners() {
				for _, parentBox := range [][12]float64{node.BoundingVolume.Box, root.BoundingVolume.Box} {
					for axis := 0; axis < 3; axis++ {
						length2, dot := 0., 0.
						for coordinate, value := range []float64{corner.X, corner.Y, corner.Z} {
							component := parentBox[3+axis*3+coordinate]
							length2 += component * component
							dot += (value - parentBox[coordinate]) * component
						}
						if math.Abs(dot) > length2+1e-3 {
							t.Fatal("generated model outside hierarchy bounds", world, parentBox)
						}
					}
				}
			}
			if child.Content == nil || !strings.HasSuffix(child.Content.Uri, ".glb") || child.Transform == nil {
				t.Fatal("not a direct model leaf", child)
			}
			if uri := child.Content.Uri; uri != "source-0/"+geohashOutputPath("tiles", node.Geohash, "surface.glb") && uri != "source-1/"+geohashOutputPath("tiles", node.Geohash, "barrier.glb") {
				t.Fatalf("unexpected road model URI %q", uri)
			}
			doc, err := gltf.Open(filepath.Join(dir, filepath.FromSlash(child.Content.Uri)))
			if err != nil {
				t.Fatal(err)
			}
			if err = road.ValidateStructuralMetadataBufferViews(doc); err != nil {
				t.Fatal(err)
			}
			if strings.HasSuffix(child.Content.Uri, "barrier.glb") {
				if doc.Extensions["EXT_structural_metadata"] == nil {
					t.Fatal("metadata lost")
				}
				instanced := false
				for _, n := range doc.Nodes {
					instanced = instanced || n.Extensions["EXT_mesh_gpu_instancing"] != nil
				}
				if !instanced {
					t.Fatal("post instancing lost")
				}
			}
		}
	}
	if err = filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() && strings.HasSuffix(path, ".json") {
			t.Fatalf("source wrote a separate tileset: %s", path)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	uri := nodes[coarse].Children[0].Content.Uri
	modelPath := filepath.Join(dir, filepath.FromSlash(uri))
	if err := os.WriteFile(modelPath, []byte("stale GLB"), 0644); err != nil {
		t.Fatal(err)
	}
	const timestamp = "20261208140000"
	layout := &roadExternalLayout{
		tileset: newCompiledTileset("road-test", timestamp), timestamp: timestamp, splitLevel: defaultTilesetSplitLevel,
	}
	if _, _, err := generateRoadSourceModels(context.Background(), table, leaves, dir, "120,30,122,32", layout, load); err != nil {
		t.Fatal(err)
	}
	mainRoot := newGeohashRoot(layout.children, 1)
	for i, model := range []string{"surface.glb", "barrier.glb"} {
		sourceDir := fmt.Sprintf("source-%d", i)
		for _, leaf := range leaves {
			node, subDir := readRoadLeafForTest(t, dir, mainRoot, sourceDir, leaf.Geohash, layout.splitLevel)
			filename := filepath.Join(subDir, filepath.FromSlash(node.Children[0].Content.Uri))
			want := filepath.Join(dir, sourceDir, filepath.FromSlash(geohashOutputPath("tiles", leaf.Geohash, model)))
			if filename != want {
				t.Fatalf("model path = %s, want %s", filename, want)
			}
			if _, err := gltf.Open(filename); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := gltf.Open(modelPath); err != nil {
		t.Fatalf("repeat build did not replace stale GLB: %v", err)
	}
	// Missing leaves must not cause a fallback to fixed-precision slicing or a DB read.
	empty, _, err := generateRoadSourceModels(context.Background(), table, nil, dir, "120,30,122,32", nil, func(context.Context, config.TableConfig, *config.GeneratedRoadConfig, roadFeatureReadOptions) (*geojson.FeatureCollection, error) {
		t.Fatal("unexpected source query")
		return nil, nil
	})
	if err != nil || len(empty) != 0 {
		t.Fatal(empty, err)
	}
	if _, err := os.Stat(modelPath); !os.IsNotExist(err) {
		t.Fatalf("empty build left previous model behind: %v", err)
	}
	if _, _, err = generateRoadSourceModels(context.Background(), table, []*GeoHashTile{leaves[0], leaves[0]}, dir, "120,30,122,32", nil, load); err == nil {
		t.Fatal("duplicate database leaf accepted")
	}
}
