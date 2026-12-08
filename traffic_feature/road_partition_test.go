package traffic_feature

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"cesium-tileset-tool/config"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/mmcloughlin/geohash"
	"github.com/qmuntal/gltf"
	"github.com/twpayne/go-geom"
	"github.com/twpayne/go-geom/encoding/geojson"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func roadMockDB(t *testing.T) (*gorm.DB, sqlmock.Sqlmock) {
	t.Helper()
	conn, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: conn}), &gorm.Config{DisableAutomaticPing: true, SkipDefaultTransaction: true, Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	return db, mock
}

func roadTestTable() GeoTable {
	return GeoTable{PartitionTableName: "road_parts", Threshold: 50, GeoTableNames: []string{"surfaces"}, TilesetSources: map[string]config.TilesetSourceConfig{
		"surfaces": {ID: "surface", ModelSource: "generated-road", Table: config.TableConfig{Name: "surfaces", PrimaryKey: "id", GeometryField: "geom"}, Road: &config.GeneratedRoadConfig{BuildType: "road_surface"}},
	}}
}

func expectRoadGeographyIndexLookup(mock sqlmock.Sqlmock, relation, indexName string) *sqlmock.ExpectedQuery {
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WithArgs(relation).WillReturnResult(sqlmock.NewResult(0, 0))
	return mock.ExpectQuery(`SELECT i.indisvalid AS valid`).WithArgs(relation, indexName)
}

func TestEnsureRoadSourceGeographyIndexes(t *testing.T) {
	db, mock := roadMockDB(t)
	sources := []config.TilesetSourceConfig{
		{Table: config.TableConfig{Name: "public.hdpsidewall", GeometryField: "shape"}},
		{Table: config.TableConfig{Name: "faces", Schema: "survey"}},
	}
	expectRoadGeographyIndexLookup(mock, `"public"."hdpsidewall"`, "idx_hdpsidewall_geog_4326_gist").
		WillReturnRows(sqlmock.NewRows([]string{"valid"}).AddRow(true))
	mock.ExpectCommit()
	expectRoadGeographyIndexLookup(mock, `"survey"."faces"`, "idx_faces_geog_4326_gist").
		WillReturnRows(sqlmock.NewRows([]string{"valid"}))
	mock.ExpectExec("SET LOCAL statement_timeout = 0").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`CREATE INDEX "idx_faces_geog_4326_gist" ON "survey"."faces" USING gist ((ST_Transform("geom", 4326)::geography))`)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	if err := ensureRoadSourceGeographyIndexes(db, sources); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureRoadSourceGeographyIndexesReturnsBuildError(t *testing.T) {
	db, mock := roadMockDB(t)
	expectRoadGeographyIndexLookup(mock, `"public"."hdpsidewall"`, "idx_hdpsidewall_geog_4326_gist").
		WillReturnRows(sqlmock.NewRows([]string{"valid"}))
	mock.ExpectExec("SET LOCAL statement_timeout = 0").WillReturnResult(sqlmock.NewResult(0, 0))
	buildErr := errors.New("permission denied")
	mock.ExpectExec(regexp.QuoteMeta(`CREATE INDEX "idx_hdpsidewall_geog_4326_gist" ON "public"."hdpsidewall" USING gist ((ST_Transform("shape", 4326)::geography))`)).
		WillReturnError(buildErr)
	mock.ExpectRollback()
	err := ensureRoadSourceGeographyIndexes(db, []config.TilesetSourceConfig{
		{Table: config.TableConfig{Name: "hdpsidewall", Schema: "public", GeometryField: "shape"}},
	})
	if !errors.Is(err, buildErr) || !strings.Contains(err.Error(), "idx_hdpsidewall_geog_4326_gist") {
		t.Fatalf("expected index name and build error, got %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestRoadGeographyIndexNameLongTable(t *testing.T) {
	table := strings.Repeat("路", 20)
	name := roadGeographyIndexName(table)
	if len(name) > 63 || !utf8.ValidString(name) || name == roadGeographyIndexName(table+"面") {
		t.Fatalf("invalid or ambiguous index name %q", name)
	}
}

// Retain small nonempty leaves and prune obsolete descendants after source changes.
func TestRoadPartitionThresholdAndPruning(t *testing.T) {
	db, mock := roadMockDB(t)
	table := roadTestTable()
	mock.ExpectQuery(`SELECT p.geohash, COUNT\(\*\) AS count`).WillReturnRows(sqlmock.NewRows([]string{"geohash", "count"}).AddRow("wtw", 51).AddRow("wtq", 10))
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT \* FROM "road_parts"`).WillReturnRows(sqlmock.NewRows([]string{"id", "geohash", "level"}).AddRow(1, "wtw", 3).AddRow(2, "wtq", 3).AddRow(3, "wtm", 3))
	mock.ExpectExec(`UPDATE "road_parts" SET`).WithArgs(true, false, 51, sqlmock.AnyArg(), 1).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`UPDATE "road_parts" SET`).WithArgs(false, false, 10, sqlmock.AnyArg(), 2).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`DELETE FROM "road_parts" WHERE geohash LIKE`).WithArgs("wtq%", 3).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectExec(`UPDATE "road_parts" SET`).WithArgs(false, false, 0, sqlmock.AnyArg(), 3).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`DELETE FROM "road_parts" WHERE geohash LIKE`).WithArgs("wtm%", 3).WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()
	if err := updateSourcePartitionCount(db, table, "", 3, projectBound{120, 30, 122, 32}); err != nil {
		t.Fatal(err)
	}
	mock.ExpectExec(`DELETE FROM "road_parts" WHERE parent_hash = .* AND level = .* AND total_count = 0`).WithArgs("wtw", 4).WillReturnResult(sqlmock.NewResult(0, 1))
	if err := cleanupSourceChildren(db, table, "wtw", 4, projectBound{}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Run the actual refinement entry point for a road source rather than skipping it.
func TestRefineUntilStableIncludesRoadSources(t *testing.T) {
	db, mock := roadMockDB(t)
	previous := AllTiles
	AllTiles = []GeoTable{roadTestTable()}
	t.Cleanup(func() { AllTiles = previous })
	expectRoadGeographyIndexLookup(mock, `"surfaces"`, "idx_surfaces_geog_4326_gist").
		WillReturnRows(sqlmock.NewRows([]string{"valid"}).AddRow(true))
	mock.ExpectCommit()
	mock.ExpectQuery(`SELECT count\(\*\) FROM "road_parts"`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	mock.ExpectQuery(`SELECT MIN\(level\) FROM "road_parts"`).WillReturnRows(sqlmock.NewRows([]string{"min"}).AddRow(3))
	mock.ExpectQuery(`SELECT p.geohash, COUNT\(\*\) AS count`).WillReturnRows(sqlmock.NewRows([]string{"geohash", "count"}).AddRow("wtw", 1))
	mock.ExpectBegin()
	mock.ExpectQuery(`SELECT \* FROM "road_parts"`).WillReturnRows(sqlmock.NewRows([]string{"id", "geohash", "level"}).AddRow(1, "wtw", 3))
	mock.ExpectExec(`UPDATE "road_parts" SET`).WithArgs(false, false, 1, sqlmock.AnyArg(), 1).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec(`DELETE FROM "road_parts" WHERE geohash LIKE`).WithArgs("wtw%", 3).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	for level := int16(3); level < MAX_GEOHASH_LEVEL; level++ {
		mock.ExpectQuery(`SELECT count\(\*\) FROM "road_parts"`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
		mock.ExpectBegin()
		mock.ExpectQuery(`SELECT \* FROM "road_parts"`).WillReturnRows(sqlmock.NewRows([]string{"id", "geohash", "level"}))
		mock.ExpectCommit()
		mock.ExpectQuery(`SELECT count\(\*\) FROM "road_parts"`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(0))
	}
	mock.ExpectQuery(`SELECT count\(\*\) FROM "road_parts"`).WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(1))
	dir := t.TempDir()
	if err := RefineUntilStable(db, "120,30,122,32", dir); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(dir, tilesetRefinementReportFilename))
	if err != nil {
		t.Fatal(err)
	}
	var report tilesetRefinementReport
	if err = json.Unmarshal(content, &report); err != nil {
		t.Fatal(err)
	}
	if report.Status != "success" || report.TablesProcessed != 1 || report.Tables[0].SourceTables[0] != "surfaces" {
		t.Fatal(report)
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Exercise production export with SQL-provided adaptive leaves and source geometry.
// No point-model lookup, MinIO request or nested road tileset is permitted.
func TestGenerateAllGeoHashTileRoadExport(t *testing.T) {
	testGenerateAllRoadLODExport(t, config.TilesetLODConfig{})
}

func TestGenerateAllGeoHashTileRoadMarking(t *testing.T) {
	db, mock := roadMockDB(t)
	var source config.TilesetSourceConfig
	if err := json.Unmarshal([]byte(`{
		"id":"markings","table":{"schema":"public","name":"markings"},
		"road":{"buildType":"road_marking","marking":{
			"width":0.2,"height":0.08,"widthField":"line_width","dashPatternField":"pattern",
			"roadIDField":"road_ref","surfaceTable":{"schema":"public","name":"road_faces"}
		}}
	}`), &source); err != nil {
		t.Fatal(err)
	}
	previous := AllTiles
	table := GeoTable{PartitionTableName: "road_parts", Threshold: 50, GeoTableNames: []string{"markings"}, TilesetSources: map[string]config.TilesetSourceConfig{"markings": source}}
	AllTiles = []GeoTable{table}
	t.Cleanup(func() { AllTiles = previous })
	query, args, err := roadPartitionCountQuery(table, source, "", 6, projectBound{120, 30, 122, 32})
	if err != nil || !strings.Contains(query, "ST_DWithin") || args[1] != "line_width" {
		t.Fatal(query, args, err)
	}
	coarse := geohash.EncodeWithPrecision(31, 121, 6)
	cell := geohash.BoundingBox(coarse)
	x, y := cell.MaxLng, (cell.MinLat+cell.MaxLat)/2
	neighbor := geohash.EncodeWithPrecision(y, x+.00005, 6)
	mark := geom.NewLineString(geom.XYZ).MustSetCoords([]geom.Coord{{x - .0001, y, 1}, {x + .0001, y, 1}})
	surface := geom.NewPolygon(geom.XYZ).MustSetCoords([][]geom.Coord{{{x - .0002, y - .0001, 10}, {x + .0002, y - .0001, 10}, {x + .0002, y + .0001, 10}, {x - .0002, y + .0001, 10}, {x - .0002, y - .0001, 10}}})
	markingJSON, err := geojson.Marshal(mark)
	if err != nil {
		t.Fatal(err)
	}
	surfaceJSON, err := geojson.Marshal(surface)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(`SELECT parent.geohash, parent.level, parent.total_count`).WillReturnRows(sqlmock.NewRows([]string{"geohash", "level", "total_count"}).AddRow(coarse, 6, 1).AddRow(neighbor, 6, 1))
	mock.ExpectQuery(`SELECT ST_AsGeoJSON.*FROM "public"."markings"`).WillReturnRows(sqlmock.NewRows([]string{"geometry", "properties", "cursor_key"}).AddRow(string(markingJSON), `{"id":1,"line_width":0.25,"pattern":"2,1","road_ref":42}`, 1))
	mock.ExpectQuery(`SELECT ST_AsGeoJSON.*FROM "public"."road_faces"`).WillReturnRows(sqlmock.NewRows([]string{"geometry", "properties", "cursor_key"}).AddRow(string(surfaceJSON), `{"id":2,"road_id":42}`, 2))
	dir := t.TempDir()
	tileset, err := generateAllGeoHashTile(db, "road-test", table.PartitionTableName, dir, "120,30,122,32")
	if err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{coarse, neighbor} {
		leaf := FindNodeByGeohash(tileset.Root, hash)
		uri := "source-0/tiles/" + hash + "/marking.glb"
		if leaf == nil || len(leaf.Children) != 1 || leaf.Children[0].Content == nil || leaf.Children[0].Content.Uri != uri {
			t.Fatalf("missing marking tile %s: %+v", uri, leaf)
		}
		path := filepath.Join(dir, filepath.FromSlash(uri))
		raw, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(raw, []byte("road_marking_dashed")) {
			t.Fatalf("missing dashed marking metadata in %s: %v", uri, err)
		}
		doc, err := gltf.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, mesh := range doc.Meshes {
			for _, primitive := range mesh.Primitives {
				position := doc.Accessors[primitive.Attributes[gltf.POSITION]]
				if position.Min[1] < 10.07 || position.Max[1] > 10.09 {
					t.Fatalf("marking did not follow the road surface: %+v", position)
				}
				if width := position.Max[2] - position.Min[2]; width < 0.249 || width > 0.251 {
					t.Fatalf("expected configured width field to produce 0.25 m, got %f", width)
				}
			}
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

// Verify configured road thresholds in the actual serialized tileset and report.
func TestGenerateAllGeoHashTileRoadConfiguredLOD(t *testing.T) {
	t.Run("shanghai", func(t *testing.T) { testGenerateAllRoadLODExport(t, shanghaiRoadLODForTest(t)) })
	t.Run("custom", func(t *testing.T) {
		lod := shanghaiRoadLODForTest(t)
		lod.Enabled = true
		lod.LOD0.GeometricError, lod.LOD1.GeometricError, lod.LOD2.GeometricError = 200, 80, 16
		testGenerateAllRoadLODExport(t, lod)
	})
}

func testGenerateAllRoadLODExport(t *testing.T, lod config.TilesetLODConfig) {
	t.Helper()
	levels, err := configuredRoadLODLevels(lod)
	if err != nil {
		t.Fatal(err)
	}
	db, mock := roadMockDB(t)
	coarse := geohash.EncodeWithPrecision(31, 121, 6)
	cell := geohash.BoundingBox(coarse)
	x, y := cell.MaxLng, cell.MinLat+(cell.MaxLat-cell.MinLat)*.37
	fine := geohash.EncodeWithPrecision(y, x+.00005, 7)
	previous := AllTiles
	table := roadTestTable()
	table.LOD = lod
	roadConfig := table.TilesetSources["surfaces"].Road
	roadConfig.Materials = map[string]config.GeneratedRoadMaterialConfig{"top": {TexturePath: "not-selected.png"}}
	roadConfig.MaterialOverrides = map[string]map[string]config.GeneratedRoadMaterialConfig{"road_surface": {"top": {Color: "#00FF00"}}}
	// Even a configured split level must not create source or hierarchy sub-tilesets.
	table.TilesetSplitLevel = 4
	AllTiles = []GeoTable{table}
	t.Cleanup(func() { AllTiles = previous })
	mock.ExpectQuery(`SELECT parent.geohash, parent.level, parent.total_count`).WillReturnRows(sqlmock.NewRows([]string{"geohash", "level", "total_count"}).AddRow(coarse, 6, 1).AddRow(fine, 7, 1))
	polygon := geom.NewPolygon(geom.XYZ).MustSetCoords([][]geom.Coord{{{x - .0001, y - .00001, 10}, {x + .0001, y - .00001, 10}, {x + .0001, y + .00001, 10}, {x - .0001, y + .00001, 10}, {x - .0001, y - .00001, 10}}})
	geometry, err := geojson.Marshal(polygon)
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectQuery(`SELECT ST_AsGeoJSON`).WillReturnRows(sqlmock.NewRows([]string{"geometry", "properties", "cursor_key"}).AddRow(string(geometry), `{"id":9007199254740993,"name":"road"}`, int64(9007199254740993)))
	dir := t.TempDir()
	tileset, err := generateAllGeoHashTile(db, "road-test", table.PartitionTableName, dir, "120,30,122,32")
	if err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{coarse, fine} {
		node := FindNodeByGeohash(tileset.Root, hash)
		if node == nil || node.Level != len(hash) || len(node.Children) != 1 {
			t.Fatal("lost database leaf", hash, node)
		}
		if node.GeometricError < roadGeometricErrorBase(levels) {
			t.Fatal("road spatial error ignored LOD settings", node.GeometricError)
		}
		content := node.Children[0]
		firstURI := content.Content.Uri
		for i, level := range levels {
			if content.GeometricError != level.GeometricError || content.Content.Uri != firstURI || content.Refine != "REPLACE" {
				t.Fatal("road LOD error/URI/refinement mismatch", content)
			}
			if i > 0 && content.Transform != nil {
				t.Fatal("LOD transform applied more than once")
			}
			if i < len(levels)-1 {
				if len(content.Children) != 1 {
					t.Fatal("missing configured road LOD")
				}
				content = content.Children[0]
			} else if len(content.Children) != 0 {
				t.Fatal("LOD3 is not terminal")
			}
		}
	}
	uniqueModels := map[string]bool{}
	models := 0
	var check func(*TileNode)
	check = func(node *TileNode) {
		if node.Content != nil {
			if !strings.HasSuffix(node.Content.Uri, ".glb") {
				t.Fatal("nested tileset content", node.Content.Uri)
			}
			if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(node.Content.Uri))); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(node.Content.Uri)))
			if err != nil || !bytes.Contains(data, []byte("9007199254740993")) {
				t.Fatal("database feature ID lost precision", err)
			}
			doc, err := gltf.Open(filepath.Join(dir, filepath.FromSlash(node.Content.Uri)))
			if err != nil {
				t.Fatal(err)
			}
			for _, mesh := range doc.Meshes {
				for _, primitive := range mesh.Primitives {
					if primitive.Material == nil {
						t.Fatal("missing surface material")
					}
					pbr := doc.Materials[*primitive.Material].PBRMetallicRoughness
					if pbr == nil || pbr.BaseColorFactor == nil || *pbr.BaseColorFactor != [4]float64{0, 1, 0, 1} {
						t.Fatal("source material override did not reach generated GLB", pbr)
					}
				}
			}
			uniqueModels[node.Content.Uri] = true
			models++
		}
		for _, child := range node.Children {
			check(child)
		}
	}
	check(tileset.Root)
	if models != 2*len(levels) || len(uniqueModels) != 2 {
		t.Fatal("LOD discarded or duplicated model files", models, uniqueModels)
	}
	tilesetJSONCount := 0
	if err = filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && entry.Name() == "tileset.json" {
			tilesetJSONCount++
		}
		return err
	}); err != nil || tilesetJSONCount != 1 {
		t.Fatal("expected one road tileset.json", tilesetJSONCount, err)
	}
	content, err := os.ReadFile(filepath.Join(dir, tilesetGenerationReportFilename))
	if err != nil {
		t.Fatal(err)
	}
	var report tilesetGenerationReport
	if err = json.Unmarshal(content, &report); err != nil {
		t.Fatal(err)
	}
	if report.Status != "success" || report.LeafTilesFound != 2 || report.LeafTilesGenerated != 2 || len(report.GeneratedRoads) != 1 || report.ExternalTilesets != 0 {
		t.Fatal(report)
	}
	if len(report.LOD) != len(levels) || report.Files.GLBFiles != 2 {
		t.Fatal("LOD report missing or GLBs duplicated", report)
	}
	for i, level := range levels {
		stats := report.LOD[i]
		if stats.GeometricError != level.GeometricError || stats.ModelGroupsAvailable != 2 {
			t.Fatal("road LOD report mismatch", stats)
		}
		if level.Level == 3 {
			if stats.TileFilesGenerated != 2 || stats.TileBytesGenerated <= 0 {
				t.Fatal("missing generated GLB statistics", stats)
			}
		} else if stats.TileFilesGenerated != 0 || stats.TileBytesGenerated != 0 {
			t.Fatal("shared GLB counted repeatedly", stats)
		}
	}
	// Check the JSON consumers actually receive, rather than just the in-memory tree.
	jsonData, err := os.ReadFile(filepath.Join(dir, "tileset.json"))
	if err != nil {
		t.Fatal(err)
	}
	var serialized Tileset
	if err = json.Unmarshal(jsonData, &serialized); err != nil {
		t.Fatal(err)
	}
	first := FindNodeByGeohash(serialized.Root, coarse).Children[0]
	for i, level := range levels {
		if first.GeometricError != level.GeometricError {
			t.Fatal("serialized road LOD ignored configuration", first.GeometricError, level.GeometricError)
		}
		if i < len(levels)-1 {
			first = first.Children[0]
		}
	}
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
