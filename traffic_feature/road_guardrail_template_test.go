package traffic_feature

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"cesium-tileset-tool/config"
	"cesium-tileset-tool/map3d/road"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/mmcloughlin/geohash"
	"github.com/qmuntal/gltf"
	"github.com/qmuntal/gltf/modeler"
	"github.com/twpayne/go-geom"
	"github.com/twpayne/go-geom/encoding/geojson"
	"gopkg.in/yaml.v3"
)

// Exercise the production database export and the actual Yuewu source configuration.
func TestGenerateAllGeoHashTileYuewuGuardrailTemplates(t *testing.T) {
	projectPath := filepath.Join("..", "networks", "config_anhui_yuewu.yaml")
	rawConfig, err := os.ReadFile(projectPath)
	if err != nil {
		t.Fatal(err)
	}
	var project struct {
		Tilesets map[string]config.TilesetConfig `yaml:"Tilesets"`
	}
	if err := yaml.Unmarshal(rawConfig, &project); err != nil {
		t.Fatal(err)
	}
	var source config.TilesetSourceConfig
	for _, candidate := range project.Tilesets["roadsurface"].Sources {
		if candidate.ID == "side_wall" {
			source = candidate
			break
		}
	}
	if source.Road == nil {
		t.Fatal("missing Yuewu side_wall source")
	}
	for subtype, path := range source.Road.NewJerseyTemplates {
		source.Road.NewJerseyTemplates[subtype] = filepath.Join("..", filepath.FromSlash(path))
	}
	for subtype, path := range source.Road.WaveBoardTemplates {
		source.Road.WaveBoardTemplates[subtype] = filepath.Join("..", filepath.FromSlash(path))
	}
	for subtype, path := range source.Road.WavePostTemplates {
		source.Road.WavePostTemplates[subtype] = filepath.Join("..", filepath.FromSlash(path))
	}
	for _, subtype := range []string{"wave_nose_end", "road_curb", "concrete_wall"} {
		material := source.Road.MaterialOverrides[subtype]["rail"]
		material.TexturePath = filepath.Join("..", filepath.FromSlash(material.TexturePath))
		source.Road.MaterialOverrides[subtype]["rail"] = material
	}
	table := GeoTable{PartitionTableName: "road_parts", TilesetSplitLevel: 6, GeoTableNames: []string{source.Table.Name},
		TilesetSources: map[string]config.TilesetSourceConfig{source.Table.Name: source}}
	prior := AllTiles
	AllTiles = []GeoTable{table}
	t.Cleanup(func() { AllTiles = prior })

	_, params, err := roadPartitionCountQuery(table, source, "", 6, projectBound{120, 30, 122, 32})
	if err != nil || fmt.Sprint(params[len(params)-1]) != "[1 15 16 21 22 25 5 6 7]" {
		t.Fatalf("wrong subtype filter for partition counts: %v, %v", params, err)
	}
	if padding, ok := params[0].(float64); !ok || padding < .51 {
		t.Fatalf("counting radius does not cover curb miters: %v", params[0])
	}
	west := geohash.EncodeWithPrecision(31, 121, 6)
	cell := geohash.BoundingBox(west)
	x, y := cell.MaxLng, (cell.MinLat+cell.MaxLat)/2
	east := geohash.EncodeWithPrecision(y, x+.00005, 6)
	rows := sqlmock.NewRows([]string{"geometry", "properties", "cursor_key"})
	codes := []int{1, 5, 6, 7, 15, 16, 21, 22, 25}
	for i, code := range codes {
		startX, endX := x-.00012, x+.00012
		if code == 21 {
			// This short segment starts west of the edge but its midpoint is east.
			startX, endX = x-.00001, x+.000025
		}
		lat := y + float64(i)*.00003
		line := geom.NewLineString(geom.XYZ).MustSetCoords([]geom.Coord{{startX, lat, 10}, {endX, lat, 10.2}})
		geometry, err := geojson.Marshal(line)
		if err != nil {
			t.Fatal(err)
		}
		rows.AddRow(string(geometry), fmt.Sprintf(`{"id":%d,"bxdl":%d,"direction":2}`, 1000+code, code), 1000+code)
	}
	db, mock := roadMockDB(t)
	mock.ExpectQuery(`SELECT parent.geohash, parent.level, parent.total_count`).
		WillReturnRows(sqlmock.NewRows([]string{"geohash", "level", "total_count"}).AddRow(west, 6, len(codes)).AddRow(east, 6, len(codes)))
	mock.ExpectQuery(`SELECT ST_AsGeoJSON.*FROM "public"."hdpsidewall".*t."bxdl"::text IN`).WillReturnRows(rows)
	mock.ExpectQuery(`SELECT ST_AsGeoJSON.*FROM "hdroad1117"`).
		WillReturnRows(sqlmock.NewRows([]string{"geometry", "properties", "cursor_key"}))

	dir := t.TempDir()
	tileset, err := generateAllGeoHashTile(db, "yuewu-test", table.PartitionTableName, dir, "120,30,122,32")
	if err != nil {
		t.Fatal(err)
	}
	type waveInstances struct {
		boards, posts [][3]float32
		featureIDs    map[uint32]bool
	}
	waves := map[string]*waveInstances{
		"wave_two":   {featureIDs: make(map[uint32]bool)},
		"wave_three": {featureIDs: make(map[uint32]bool)},
	}
	for _, hash := range []string{west, east} {
		leaf, subDir := readRoadLeafForTest(t, dir, tileset.Root, "side_wall", hash, table.TilesetSplitLevel)
		if len(leaf.Children) != 1 || leaf.Children[0].Content == nil {
			t.Fatalf("missing guardrail GLB in %s", hash)
		}
		filename := filepath.Join(subDir, filepath.FromSlash(leaf.Children[0].Content.Uri))
		raw, err := os.ReadFile(filename)
		if err != nil {
			t.Fatal(err)
		}
		for _, subtype := range []string{"wave_two", "wave_three", "wave_nose_end", "new_jersey", "new_jersey_without_rail", "road_curb", "concrete_wall"} {
			// The shared metadata table retains all source records.
			if !bytes.Contains(raw, []byte("barrier_"+subtype)) {
				t.Fatalf("%s missing metadata for %s", hash, subtype)
			}
		}
		doc, err := gltf.Open(filename)
		if err != nil {
			t.Fatal(err)
		}
		if err := road.ValidateStructuralMetadataBufferViews(doc); err != nil {
			t.Fatal(err)
		}
		templates := make(map[string]int)
		for _, node := range doc.Nodes {
			for kind, instances := range waves {
				switch node.Name {
				case "barrier_" + kind + "_board":
					positions, ids := guardrailInstancesForTest(t, doc, node)
					instances.boards = append(instances.boards, positions...)
					for _, id := range ids {
						instances.featureIDs[id] = true
					}
				case "barrier_" + kind + "_post":
					positions, ids := guardrailInstancesForTest(t, doc, node)
					instances.posts = append(instances.posts, positions...)
					for _, id := range ids {
						instances.featureIDs[id] = true
					}
					wantMesh := filepath.Base(source.Road.WavePostTemplates[kind])
					if mesh := doc.Meshes[*node.Mesh]; mesh.Name != wantMesh {
						t.Fatalf("%s: post mesh %q, want %q", hash, mesh.Name, wantMesh)
					}
				case "guardrail-supports", "guardrail-three-wave-supports":
					t.Fatalf("%s: unexpected procedural post node %s", hash, node.Name)
				}
			}
			if !strings.HasPrefix(node.Name, "barrier_new_jersey") {
				continue
			}
			if node.Mesh == nil || node.Extensions["EXT_mesh_gpu_instancing"] == nil || node.Extensions["EXT_instance_features"] == nil {
				t.Fatalf("%s has an invalid template node: %s", hash, node.Name)
			}
			templates[node.Name] = len(doc.Meshes[*node.Mesh].Primitives)
		}
		if templates["barrier_new_jersey"] != 1 || templates["barrier_new_jersey_without_rail"] != 1 {
			t.Fatalf("%s missing plain concrete templates: %v", hash, templates)
		}
		if hash == east && templates["barrier_new_jersey_with_rail"] != 4 || hash == west && templates["barrier_new_jersey_with_rail"] != 0 {
			t.Fatalf("%s: transverse template should belong only to its midpoint cell: %v", hash, templates)
		}
	}
	for kind, instances := range waves {
		if len(instances.boards) != 6 || len(instances.posts) != 5 || len(instances.featureIDs) != 1 {
			t.Fatalf("%s: got %d boards, %d posts and feature IDs %v", kind, len(instances.boards), len(instances.posts), instances.featureIDs)
		}
		sort.Slice(instances.boards, func(i, j int) bool { return instances.boards[i][0] < instances.boards[j][0] })
		sort.Slice(instances.posts, func(i, j int) bool { return instances.posts[i][0] < instances.posts[j][0] })
		baseHeight := .445
		if kind == "wave_three" {
			baseHeight = .444
		}
		for i, post := range instances.posts {
			joint := instances.boards[i+1]
			if math.Abs(float64(post[0]-joint[0])) > .001 || math.Abs(float64(post[2]-joint[2])) > .001 ||
				math.Abs(float64(joint[1]-post[1])-baseHeight) > .001 {
				t.Fatalf("%s: post %v does not line up with board joint %v", kind, post, joint)
			}
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func guardrailInstancesForTest(t *testing.T, doc *gltf.Document, node *gltf.Node) ([][3]float32, []uint32) {
	t.Helper()
	if node.Mesh == nil || node.Extensions["EXT_instance_features"] == nil {
		t.Fatalf("%s is missing its template mesh or feature metadata", node.Name)
	}
	gpu := node.Extensions["EXT_mesh_gpu_instancing"]
	if gpu == nil {
		t.Fatalf("%s is missing GPU instancing", node.Name)
	}
	raw, err := json.Marshal(gpu)
	if err != nil {
		t.Fatal(err)
	}
	var extension struct {
		Attributes map[string]int `json:"attributes"`
	}
	if err := json.Unmarshal(raw, &extension); err != nil {
		t.Fatal(err)
	}
	translation, hasTranslation := extension.Attributes["TRANSLATION"]
	featureIDs, hasFeatureIDs := extension.Attributes["_FEATURE_ID_0"]
	if !hasTranslation || !hasFeatureIDs {
		t.Fatalf("%s is missing translation or feature ID accessors", node.Name)
	}
	positions, err := modeler.ReadPosition(doc, doc.Accessors[translation], nil)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := modeler.ReadIndices(doc, doc.Accessors[featureIDs], nil)
	if err != nil || len(ids) != len(positions) {
		t.Fatalf("%s: invalid instance feature IDs: %v, %v", node.Name, ids, err)
	}
	return positions, ids
}
