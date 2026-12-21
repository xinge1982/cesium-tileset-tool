package traffic_feature

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"cesium-tileset-tool/config"
	"github.com/DATA-DOG/go-sqlmock"
	"github.com/mmcloughlin/geohash"
	"github.com/qmuntal/gltf"
	log "github.com/sirupsen/logrus"
	"github.com/twpayne/go-geom"
	"github.com/twpayne/go-geom/encoding/geojson"
	"gopkg.in/yaml.v3"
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

func expectRoadIndexLookup(mock sqlmock.Sqlmock, relation, indexName string) *sqlmock.ExpectedQuery {
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WithArgs(relation).WillReturnResult(sqlmock.NewResult(0, 0))
	return mock.ExpectQuery(`SELECT .*AS valid`).WithArgs(relation, indexName)
}

func expectRoadCursorLookup(mock sqlmock.Sqlmock, relation, column string, exists bool) {
	mock.ExpectBegin()
	mock.ExpectExec(`SELECT pg_advisory_xact_lock`).WithArgs(relation).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery(`SELECT EXISTS.*pg_catalog.pg_index`).WithArgs(relation, column).
		WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(exists))
}

func expectExistingRoadIndex(mock sqlmock.Sqlmock, relation, name string) {
	expectRoadIndexLookup(mock, relation, name).WillReturnRows(sqlmock.NewRows([]string{"valid"}).AddRow(true))
	mock.ExpectCommit()
}

func expectRoadPartitionIndexes(mock sqlmock.Sqlmock, relation, name string) {
	expectExistingRoadIndex(mock, relation, "idx_"+name+"_bbox")
	expectExistingRoadIndex(mock, relation, "idx_"+name+"_level_parent_hash")
}

func TestEnsureRoadBuildIndexes(t *testing.T) {
	db, mock := roadMockDB(t)
	source := config.TilesetSourceConfig{
		Table: config.TableConfig{Schema: "public", Name: "marking", GeometryField: "shape"},
		Road: &config.GeneratedRoadConfig{
			BuildType:       "road_marking",
			CenterlineTable: &config.TableConfig{Name: "survey.centers", PrimaryKey: "hroad_id"},
			Marking:         config.GeneratedRoadMarkingConfig{SurfaceTable: &config.TableConfig{Name: "survey.faces"}},
		},
	}
	expectExistingRoadIndex(mock, `"survey"."road_parts"`, "idx_road_parts_bbox")
	expectRoadIndexLookup(mock, `"survey"."road_parts"`, "idx_road_parts_level_parent_hash").
		WillReturnRows(sqlmock.NewRows([]string{"valid"}))
	mock.ExpectExec("SET LOCAL statement_timeout = 0").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`CREATE INDEX "idx_road_parts_level_parent_hash" ON "survey"."road_parts" USING btree ("level", "parent_hash")`)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	expectRoadIndexLookup(mock, `"public"."marking"`, "idx_marking_shape_4326_gist").
		WillReturnRows(sqlmock.NewRows([]string{"valid"}))
	mock.ExpectExec("SET LOCAL statement_timeout = 0").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`CREATE INDEX "idx_marking_shape_4326_gist" ON "public"."marking" USING gist ((ST_Transform("shape", 4326)))`)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	expectRoadCursorLookup(mock, `"public"."marking"`, "id", true)
	mock.ExpectCommit()
	expectExistingRoadIndex(mock, `"public"."marking"`, "idx_marking_geog_4326_gist")
	expectExistingRoadIndex(mock, `"survey"."centers"`, "idx_centers_geom_4326_gist")
	expectRoadCursorLookup(mock, `"survey"."centers"`, "hroad_id", false)
	mock.ExpectQuery(`SELECT .*AS valid`).WithArgs(`"survey"."centers"`, "idx_centers_hroad_id_cursor").
		WillReturnRows(sqlmock.NewRows([]string{"valid"}))
	mock.ExpectExec("SET LOCAL statement_timeout = 0").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec(regexp.QuoteMeta(`CREATE INDEX "idx_centers_hroad_id_cursor" ON "survey"."centers" USING btree ("hroad_id")`)).
		WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectCommit()
	expectExistingRoadIndex(mock, `"survey"."faces"`, "idx_faces_geom_4326_gist")
	expectRoadCursorLookup(mock, `"survey"."faces"`, "id", true)
	mock.ExpectCommit()
	if err := ensureRoadBuildIndexes(db, GeoTable{PartitionTableName: "survey.road_parts"}, []config.TilesetSourceConfig{source, source}); err != nil {
		t.Fatal(err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureRoadBuildIndexReturnsBuildError(t *testing.T) {
	db, mock := roadMockDB(t)
	expectRoadIndexLookup(mock, `"public"."hdpsidewall"`, "idx_hdpsidewall_geog_4326_gist").
		WillReturnRows(sqlmock.NewRows([]string{"valid"}))
	mock.ExpectExec("SET LOCAL statement_timeout = 0").WillReturnResult(sqlmock.NewResult(0, 0))
	buildErr := errors.New("permission denied")
	ddl := `USING gist ((ST_Transform("shape", 4326)::geography))`
	mock.ExpectExec(regexp.QuoteMeta(`CREATE INDEX "idx_hdpsidewall_geog_4326_gist" ON "public"."hdpsidewall" ` + ddl)).
		WillReturnError(buildErr)
	mock.ExpectRollback()
	err := ensureRoadIndex(db, `"public"."hdpsidewall"`, roadIndex{name: "idx_hdpsidewall_geog_4326_gist", definition: ddl})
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
	expectRoadPartitionIndexes(mock, `"road_parts"`, "road_parts")
	expectExistingRoadIndex(mock, `"surfaces"`, "idx_surfaces_geom_4326_gist")
	expectRoadCursorLookup(mock, `"surfaces"`, "id", true)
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
// The road build needs no point-model lookup or MinIO request.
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
	table := GeoTable{PartitionTableName: "road_parts", Threshold: 50, TilesetSplitLevel: 7, GeoTableNames: []string{"markings"}, TilesetSources: map[string]config.TilesetSourceConfig{"markings": source}}
	AllTiles = []GeoTable{table}
	t.Cleanup(func() { AllTiles = previous })
	query, args, err := roadPartitionCountQuery(table, source, "", 6, projectBound{120, 30, 122, 32})
	if err != nil || strings.Count(query, "ST_DWithin(") != 2 || !strings.Contains(query, "SELECT COALESCE(MAX(2 *") ||
		args[1] != "line_width" || args[8] != "line_width" || len(args) != strings.Count(query, "?") {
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
		leaf, subDir := readRoadLeafForTest(t, dir, tileset.Root, "markings", hash, table.TilesetSplitLevel)
		if len(leaf.Children) != 1 || leaf.Children[0].Content == nil {
			t.Fatalf("missing marking tile %s: %+v", hash, leaf)
		}
		filename := filepath.Join(subDir, filepath.FromSlash(leaf.Children[0].Content.Uri))
		expected := filepath.Join(dir, "markings", "tiles", hash[:2], hash[:4], hash, "marking.glb")
		if filename != expected {
			t.Fatalf("marking GLB path = %s, want %s", filename, expected)
		}
		raw, err := os.ReadFile(filename)
		if err != nil || !bytes.Contains(raw, []byte("road_marking_dashed")) {
			t.Fatalf("missing dashed marking metadata in %s: %v", filename, err)
		}
		doc, err := gltf.Open(filename)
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

func TestGenerateAllGeoHashTileRoadMarkSurface(t *testing.T) {
	testGenerateAllGeoHashTileRoadMarkSurface(t, false)
}

func TestGenerateAllGeoHashTileRoadMarkSurfaceSkipsInvalidMesh(t *testing.T) {
	testGenerateAllGeoHashTileRoadMarkSurface(t, true)
}

func testGenerateAllGeoHashTileRoadMarkSurface(t *testing.T, includeInvalid bool) {
	t.Helper()
	db, mock := roadMockDB(t)
	var source config.TilesetSourceConfig
	if err := yaml.Unmarshal([]byte(`
id: mark-surfaces
modelSource: generated-road
table:
  schema: public
  name: road_mark_surface
  primaryKey: gid
  geometryField: shape
road:
  buildType: road_mark_surface
  marking:
    colorField: paint
    roadIDField: road_ref
    surfaceTable:
      schema: public
      name: road_faces
`), &source); err != nil {
		t.Fatal(err)
	}

	const tableName = "road_mark_surface"
	table := GeoTable{PartitionTableName: "road_parts", Threshold: 50, TilesetSplitLevel: 7,
		GeoTableNames: []string{tableName}, TilesetSources: map[string]config.TilesetSourceConfig{tableName: source}}
	previous := AllTiles
	AllTiles = []GeoTable{table}
	t.Cleanup(func() { AllTiles = previous })

	query, _, err := roadPartitionCountQuery(table, source, "", 6, projectBound{120, 30, 122, 32})
	if err != nil || !strings.Contains(query, `ON ST_Intersects(ST_Transform(t."shape",4326), p.bbox)`) {
		t.Fatal(query, err)
	}
	west := geohash.EncodeWithPrecision(31, 121, 6)
	cell := geohash.BoundingBox(west)
	x, y := cell.MaxLng, (cell.MinLat+cell.MaxLat)/2
	east := geohash.EncodeWithPrecision(y, x+.00005, 6)
	rectangle := func(halfSize, z float64) [][]geom.Coord {
		return [][]geom.Coord{{
			{x - halfSize, y - halfSize, z}, {x + halfSize, y - halfSize, z},
			{x + halfSize, y + halfSize, z}, {x - halfSize, y + halfSize, z},
			{x - halfSize, y - halfSize, z},
		}}
	}
	mark := geom.NewMultiPolygon(geom.XYZ).MustSetCoords([][][]geom.Coord{rectangle(.00003, 1)})
	surface := geom.NewPolygon(geom.XYZ).MustSetCoords(rectangle(.0002, 10))
	markJSON, err := geojson.Marshal(mark)
	if err != nil {
		t.Fatal(err)
	}
	surfaceJSON, err := geojson.Marshal(surface)
	if err != nil {
		t.Fatal(err)
	}

	const badID = int64(9007199254740993)
	const goodID = int64(9007199254740995)
	rows := sqlmock.NewRows([]string{"geometry", "properties", "cursor_key"})
	if includeInvalid {
		// The valid first polygon must also be discarded when the second part
		// cannot produce a triangle.
		a, b := geom.Coord{x, y, 1}, geom.Coord{x + .00001, y, 1}
		bad := geom.NewMultiPolygon(geom.XYZ).MustSetCoords([][][]geom.Coord{
			rectangle(.000025, 1), {{a, b, a, b, a}},
		})
		badJSON, err := geojson.Marshal(bad)
		if err != nil {
			t.Fatal(err)
		}
		rows.AddRow(string(badJSON), `{"gid":9007199254740993,"paint":"#FF0000","road_ref":42}`, badID)
	}
	rows.AddRow(string(markJSON), `{"gid":9007199254740995,"paint":"#FFFF00","road_ref":42}`, goodID)
	mock.ExpectQuery(`SELECT parent.geohash, parent.level, parent.total_count`).
		WillReturnRows(sqlmock.NewRows([]string{"geohash", "level", "total_count"}).AddRow(west, 6, 1).AddRow(east, 6, 1))
	mock.ExpectQuery(`SELECT ST_AsGeoJSON.*FROM "public"."road_mark_surface".*ORDER BY t."gid"`).WillReturnRows(rows)
	mock.ExpectQuery(`SELECT ST_AsGeoJSON.*FROM "public"."road_faces"`).
		WillReturnRows(sqlmock.NewRows([]string{"geometry", "properties", "cursor_key"}).AddRow(string(surfaceJSON), `{"id":2,"road_id":42}`, 2))

	var logs bytes.Buffer
	if includeInvalid {
		logger := log.StandardLogger()
		previousOutput := logger.Out
		logger.SetOutput(&logs)
		t.Cleanup(func() { logger.SetOutput(previousOutput) })
	}
	dir := t.TempDir()
	tileset, err := generateAllGeoHashTile(db, "road-test", table.PartitionTableName, dir, "120,30,122,32")
	if err != nil {
		t.Fatal(err)
	}
	if includeInvalid {
		logged := false
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, "Skipping road marking surface with invalid triangle mesh") &&
				strings.Contains(line, "public.road_mark_surface") && strings.Contains(line, "9007199254740993") {
				logged = true
			}
		}
		if !logged {
			t.Fatalf("missing warning with database source and exact primary key: %s", logs.String())
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "tileset.json")); err != nil {
		t.Fatal(err)
	}
	reportJSON, err := os.ReadFile(filepath.Join(dir, "tileset-generation-report.json"))
	if err != nil {
		t.Fatal(err)
	}
	// Decode the public JSON fields independently of the producer struct.
	var report struct {
		Status string `json:"status"`
		Count  *int   `json:"skippedRoadMarkSurfaceCount"`
		Items  []struct {
			SourceTable string `json:"sourceTable"`
			FeatureID   string `json:"featureId"`
			Reason      string `json:"reason"`
		} `json:"skippedRoadMarkSurfaces"`
	}
	if err := json.Unmarshal(reportJSON, &report); err != nil {
		t.Fatal(err)
	}
	wantCount := 0
	if includeInvalid {
		wantCount = 1
	}
	if report.Status != "success" || report.Count == nil || *report.Count != wantCount ||
		report.Items == nil || len(report.Items) != wantCount {
		t.Fatalf("unexpected skipped-feature report: %s", reportJSON)
	}
	if includeInvalid {
		item := report.Items[0]
		if item.SourceTable != "public.road_mark_surface" || item.FeatureID != "9007199254740993" ||
			!strings.Contains(item.Reason, "invalid road mark surface triangulation") {
			t.Fatalf("unexpected skip details: %+v", item)
		}
	}
	for _, hash := range []string{west, east} {
		leaf, subDir := readRoadLeafForTest(t, dir, tileset.Root, "mark-surfaces", hash, table.TilesetSplitLevel)
		if len(leaf.Children) != 1 || leaf.Children[0].Content == nil {
			t.Fatalf("missing marking surface tile %s: %+v", hash, leaf)
		}
		filename := filepath.Join(subDir, filepath.FromSlash(leaf.Children[0].Content.Uri))
		expected := filepath.Join(dir, "mark-surfaces", filepath.FromSlash(geohashOutputPath("tiles", hash, "mark-surface.glb")))
		if filename != expected {
			t.Fatalf("marking surface GLB path = %s, want %s", filename, expected)
		}
		raw, err := os.ReadFile(filename)
		if err != nil || !bytes.Contains(raw, []byte("9007199254740995")) || !bytes.Contains(raw, []byte(tableName)) {
			t.Fatalf("missing marking surface metadata in %s: %v", filename, err)
		}
		if bytes.Contains(raw, []byte("9007199254740993")) {
			t.Fatalf("skipped source geometry leaked into %s", filename)
		}
		doc, err := gltf.Open(filename)
		if err != nil {
			t.Fatal(err)
		}
		if len(doc.Meshes) != 1 || len(doc.Meshes[0].Primitives) != 1 || doc.Extensions["EXT_structural_metadata"] == nil {
			t.Fatalf("missing marked polygon shape or metadata in %s", filename)
		}
		primitive := doc.Meshes[0].Primitives[0]
		position := doc.Accessors[primitive.Attributes[gltf.POSITION]]
		if position.Min[1] < 10.04 || position.Max[1] > 10.06 {
			t.Fatalf("marking surface did not follow the reference road: %+v", position)
		}
		color := doc.Materials[*primitive.Material].PBRMetallicRoughness.BaseColorFactor
		if color == nil || *color != [4]float64{1, 1, 0, 1} {
			t.Fatalf("expected the configured paint field to produce yellow, got %v", color)
		}
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func readRoadLeafForTest(t *testing.T, outputDir string, root *TileNode, sourceDir, leafHash string, splitLevel int) (*TileNode, string) {
	t.Helper()
	groupHash := leafHash[:min(len(leafHash), splitLevel)]
	expected := path.Join(sourceDir, externalTilesetRelativePath(groupHash))
	if path.Base(expected) != "node.json" {
		t.Fatalf("unexpected external tileset filename: %s", expected)
	}
	var placeholder *TileNode
	var find func(*TileNode)
	find = func(node *TileNode) {
		if node.Content != nil && strings.HasPrefix(node.Content.Uri, expected+"?t=") {
			placeholder = node
			return
		}
		for _, child := range node.Children {
			find(child)
		}
	}
	find(root)
	if placeholder == nil || placeholder.Geohash != groupHash || len(placeholder.Children) != 0 {
		t.Fatalf("missing external tile for %s: %+v", expected, placeholder)
	}
	filename := filepath.Join(outputDir, filepath.FromSlash(expected))
	data, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	var shard Tileset
	if err := json.Unmarshal(data, &shard); err != nil {
		t.Fatal(err)
	}
	if shard.Asset.Version != "1.1" || shard.Root == nil || shard.Root.Geohash != groupHash ||
		shard.Root.BoundingVolume.Box != placeholder.BoundingVolume.Box || shard.Root.Transform != nil {
		t.Fatalf("invalid external tileset %s: %+v", expected, shard)
	}
	leaf := FindNodeByGeohash(shard.Root, leafHash)
	if leaf == nil {
		t.Fatalf("missing leaf %s in %s", leafHash, expected)
	}
	return leaf, filepath.Dir(filename)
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
	// Exercise a shared prefix above the adaptive database leaves.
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
	// Verify the JSON consumers actually receive, including the references across files.
	jsonData, err := os.ReadFile(filepath.Join(dir, "tileset.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(jsonData, tileset); err != nil {
		t.Fatal(err)
	}
	groups := map[string]bool{}
	uniqueModels := map[string]bool{}
	for _, hash := range []string{coarse, fine} {
		groups[hash[:table.TilesetSplitLevel]] = true
		node, subDir := readRoadLeafForTest(t, dir, tileset.Root, "surface", hash, table.TilesetSplitLevel)
		if node.Level != len(hash) || len(node.Children) != 1 || node.Children[0].Content == nil {
			t.Fatal("lost database leaf", hash, node)
		}
		if node.GeometricError < roadGeometricErrorBase(levels) {
			t.Fatal("road spatial error ignored LOD settings", node.GeometricError)
		}
		content := node.Children[0]
		firstURI := content.Content.Uri
		filename := filepath.Join(subDir, filepath.FromSlash(firstURI))
		expected := filepath.Join(dir, "surface", filepath.FromSlash(geohashOutputPath("tiles", hash, "surface.glb")))
		if filename != expected {
			t.Fatalf("surface GLB path = %s, want %s", filename, expected)
		}
		uniqueModels[filename] = true
		for i, level := range levels {
			if content.Content == nil || content.GeometricError != level.GeometricError || content.Content.Uri != firstURI || content.Refine != "REPLACE" {
				t.Fatal("road LOD error/URI/refinement mismatch", content)
			}
			if (i == 0) != (content.Transform != nil) {
				t.Fatal("road LOD transform should occur on the first level")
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
		data, err := os.ReadFile(filename)
		if err != nil || !bytes.Contains(data, []byte("9007199254740993")) {
			t.Fatal("database feature ID lost precision", err)
		}
		doc, err := gltf.Open(filename)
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
	}
	if len(uniqueModels) != 2 {
		t.Fatal("expected a distinct GLB per leaf", uniqueModels)
	}
	content, err := os.ReadFile(filepath.Join(dir, tilesetGenerationReportFilename))
	if err != nil {
		t.Fatal(err)
	}
	var report tilesetGenerationReport
	if err = json.Unmarshal(content, &report); err != nil {
		t.Fatal(err)
	}
	if report.Status != "success" || report.LeafTilesFound != 2 || report.LeafTilesGenerated != 2 || len(report.GeneratedRoads) != 1 || report.ExternalTilesets != len(groups) || report.Files.ExternalTilesetJSONFiles != len(groups) {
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
	if err = mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
