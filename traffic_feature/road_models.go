package traffic_feature

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"cesium-tileset-tool/config"
	"cesium-tileset-tool/map3d/road"
	roadcommon "cesium-tileset-tool/map3d/road/common"
	"cesium-tileset-tool/pg"
	log "github.com/sirupsen/logrus"
	"github.com/twpayne/go-geom"
	"github.com/twpayne/go-geom/encoding/geojson"
	"gorm.io/gorm"
)

const ModelSourceExisting = "existing"
const ModelSourceGeneratedRoad = "generated-road"

// Distinguish geometry generation from existing GLB acquisition explicitly.
// Table names alone must not reclassify existing facility/building model sources.
func ResolveModelSource(source config.TilesetSourceConfig) (string, error) {
	mode := strings.TrimSpace(source.ModelSource)
	if mode == "" {
		if source.Road != nil {
			mode = ModelSourceGeneratedRoad
		} else {
			mode = ModelSourceExisting
		}
	}
	switch mode {
	case ModelSourceExisting:
		if source.Road != nil {
			return "", fmt.Errorf("source %s combines existing models with road generation", source.ID)
		}
	case ModelSourceGeneratedRoad:
		if source.Road == nil {
			return "", fmt.Errorf("source %s requires road generation settings", source.ID)
		}
		switch source.Road.BuildType {
		case string(road.BuildTypeRoadSurface), string(road.BuildTypeRoadMarkSurface):
		case string(road.BuildTypeRoadSideWall):
			options := barrierSubtypeOptions(source.Road)
			if _, err := road.BarrierSweepPadding(options); err != nil {
				return "", fmt.Errorf("source %s: %w", source.ID, err)
			}
			if err := road.ValidateAntiGlareTemplates(options); err != nil {
				return "", fmt.Errorf("source %s: %w", source.ID, err)
			}
		case string(road.BuildTypeRoadMarking):
			if err := roadMarkingOptionsFromConfig(source.Road.Marking).Validate(); err != nil {
				return "", fmt.Errorf("source %s: %w", source.ID, err)
			}
		default:
			return "", fmt.Errorf("unsupported road buildType %q", source.Road.BuildType)
		}
		if source.Road.BatchSize < 0 {
			return "", fmt.Errorf("source %s road batchSize must be positive or zero for the default", source.ID)
		}
		materials, overrides := roadMaterialOptionsFromConfig(source.Road)
		if err := road.ValidateRoadMaterials(road.BuildType(source.Road.BuildType), materials, overrides); err != nil {
			return "", fmt.Errorf("source %s: %w", source.ID, err)
		}
	default:
		return "", fmt.Errorf("unsupported modelSource %q", mode)
	}
	return mode, nil
}

// Select sources with road geometry settings for the road-only partition pipeline.
func roadModelSources(table GeoTable) ([]config.TilesetSourceConfig, error) {
	sources := []config.TilesetSourceConfig{}
	directories := make(map[string]string)
	for _, name := range table.GeoTableNames {
		source := table.TilesetSources[name]
		if _, err := ResolveModelSource(source); err != nil {
			return nil, err
		}
		if source.Road == nil {
			continue
		}
		if source.Table.Name == "" {
			return nil, fmt.Errorf("generated road source %s has no table", source.ID)
		}
		// Older configs can omit id, so retain a stable table-based directory.
		if source.ID == "" {
			source.ID = source.Table.Name
		}
		key := strings.ToLower(source.ID)
		if !validRoadSourceDirectory(key) {
			return nil, fmt.Errorf("road source %q requires a valid output directory name", source.ID)
		}
		if previous, exists := directories[key]; exists {
			return nil, fmt.Errorf("road sources %q and %q use the same output directory %q", previous, name, source.ID)
		}
		directories[key] = name
		sources = append(sources, source)
	}
	if len(sources) > 0 && len(sources) != len(table.GeoTableNames) {
		return nil, fmt.Errorf("tileset %q requires separate configurations for sources with and without road generation settings", table.PartitionTableName)
	}
	return sources, nil
}

func validRoadSourceDirectory(name string) bool {
	switch name {
	case "", "road-models", "tileset.json", tileModelRootDir, externalTilesetRootDir,
		tilesetGenerationReportFilename, tilesetRefinementReportFilename:
		return false
	}
	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") {
		return false
	}
	for _, c := range name {
		if !unicode.IsLetter(c) && !unicode.IsNumber(c) && c != '-' && c != '_' && c != '.' {
			return false
		}
	}
	// Reject Windows device names, including when followed by an extension.
	base, _, _ := strings.Cut(name, ".")
	switch base {
	case "con", "prn", "aux", "nul":
		return false
	}
	if strings.HasPrefix(base, "com") || strings.HasPrefix(base, "lpt") {
		for _, digit := range "123456789¹²³" {
			if base[3:] == string(digit) {
				return false
			}
		}
	}
	return true
}

// Report source geometry generated directly into the database leaf hierarchy.
type GeneratedRoadOutput struct {
	SourceID        string `json:"sourceID"`
	Table           string `json:"table"`
	BuildType       string `json:"buildType"`
	Tiles           int    `json:"tiles"`
	SourceInstances int    `json:"sourceInstances"`
	GLBBytes        int64  `json:"glbBytes"`
}

const defaultRoadFeatureBatchSize = 1000

// Pass the selected project range and query batch size to every geometry source.
type roadFeatureReadOptions struct {
	Bound     [4]float64
	BatchSize int
}

type roadFeatureLoader func(context.Context, config.TableConfig, *config.GeneratedRoadConfig, roadFeatureReadOptions) (*geojson.FeatureCollection, error)

type roadExternalLayout struct {
	onSkippedRoadMarkSurface func(road.SkippedRoadMarkSurface)
	tileset                  *Tileset
	splitLevel               int
	timestamp                string
	children                 []*TileNode
	count                    int
}

// Keep overlapping road exports in this process from replacing each other's models.
var roadModelOutputMu sync.Mutex

// Build GLBs for the database leaves selected by the refinement pass.
// The caller owns the tileset hierarchy.
func GenerateRoadSourceModels(ctx context.Context, db *gorm.DB, table GeoTable, leaves []*GeoHashTile, outputDirectory, bound string) (map[string]*TileNode, []GeneratedRoadOutput, error) {
	roadModelOutputMu.Lock()
	defer roadModelOutputMu.Unlock()
	return generateRoadSourceModelsFromDB(ctx, db, table, leaves, outputDirectory, bound, nil)
}

func generateRoadSourceModelsFromDB(ctx context.Context, db *gorm.DB, table GeoTable, leaves []*GeoHashTile, outputDirectory, bound string, layout *roadExternalLayout) (map[string]*TileNode, []GeneratedRoadOutput, error) {
	if db == nil {
		return nil, nil, fmt.Errorf("road generation database is nil")
	}
	return generateRoadSourceModels(ctx, table, leaves, outputDirectory, bound, layout, func(ctx context.Context, t config.TableConfig, options *config.GeneratedRoadConfig, readOptions roadFeatureReadOptions) (*geojson.FeatureCollection, error) {
		return readRoadFeatureCollection(ctx, db, t, options, readOptions)
	})
}

// Load complete features intersecting the requested range, then clip meshes at leaf edges.
func generateRoadSourceModels(ctx context.Context, table GeoTable, leaves []*GeoHashTile, outputDirectory, bound string, layout *roadExternalLayout, load roadFeatureLoader) (map[string]*TileNode, []GeneratedRoadOutput, error) {
	sources, err := roadModelSources(table)
	if err != nil {
		return nil, nil, err
	}
	levels, err := configuredRoadLODLevels(table.LOD)
	if err != nil {
		return nil, nil, err
	}
	nodes := map[string]*TileNode{}
	outputs := []GeneratedRoadOutput{}
	if len(sources) == 0 {
		return nodes, outputs, nil
	}
	if ctx == nil || load == nil || outputDirectory == "" {
		return nil, nil, fmt.Errorf("road generation requires context, loader and output directory")
	}
	bounds, err := road.ParseRoadSurfaceBound(bound)
	if err != nil {
		return nil, nil, err
	}
	hashes := make([]string, 0, len(leaves))
	byHash := map[string]*GeoHashTile{}
	for _, leaf := range leaves {
		if leaf == nil || leaf.Level != len(leaf.Geohash) {
			return nil, nil, fmt.Errorf("invalid road database leaf")
		}
		if _, exists := byHash[leaf.Geohash]; exists {
			return nil, nil, fmt.Errorf("duplicate road database leaf %s", leaf.Geohash)
		}
		byHash[leaf.Geohash] = leaf
		hashes = append(hashes, leaf.Geohash)
	}
	if err = ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err = os.MkdirAll(outputDirectory, 0755); err != nil {
		return nil, nil, err
	}
	stagingDir, err := os.MkdirTemp(outputDirectory, ".road-build-")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(stagingDir)
	started := time.Now()
	log.Infof("Road model generation started: sources=%d leaf_tiles=%d", len(sources), len(hashes))
	for i, source := range sources {
		if len(hashes) == 0 {
			break
		}
		if err = ctx.Err(); err != nil {
			return nil, nil, err
		}
		options := source.Road
		batchSize := options.BatchSize
		if batchSize == 0 {
			batchSize = defaultRoadFeatureBatchSize
		}
		sourceStarted := time.Now()
		sourceLog := log.WithFields(log.Fields{
			"source": fmt.Sprintf("%d/%d", i+1, len(sources)), "table": source.Table.Name,
			"schema": source.Table.Schema, "build_type": options.BuildType,
		})
		sourceLog.Infof("Reading road source: batch_size=%d", batchSize)
		readOptions := roadFeatureReadOptions{Bound: bounds, BatchSize: batchSize}
		collection, err := load(ctx, source.Table, options, readOptions)
		if err != nil {
			return nil, nil, fmt.Errorf("load road source %s: %w", source.Table.Name, err)
		}
		if collection == nil || len(collection.Features) == 0 {
			sourceLog.Infof("Road source skipped: no features in range, elapsed=%s", time.Since(sourceStarted).Round(time.Millisecond))
			continue
		}
		sourceLog.Infof("Road source read: features=%d elapsed=%s", len(collection.Features), time.Since(sourceStarted).Round(time.Millisecond))
		var centerlines *geojson.FeatureCollection
		if options.CenterlineTable != nil {
			centerlineStarted := time.Now()
			sourceLog.Infof("Reading road centerlines: centerline_table=%s", options.CenterlineTable.Name)
			centerlines, err = load(ctx, *options.CenterlineTable, nil, readOptions)
			if err != nil {
				return nil, nil, err
			}
			count := 0
			if centerlines != nil {
				count = len(centerlines.Features)
			}
			sourceLog.Infof("Road centerlines read: features=%d elapsed=%s", count, time.Since(centerlineStarted).Round(time.Millisecond))
		}
		var surfaces *geojson.FeatureCollection
		isMarking := options.BuildType == string(road.BuildTypeRoadMarking) || options.BuildType == string(road.BuildTypeRoadMarkSurface)
		if isMarking && options.Marking.SurfaceTable != nil {
			surfaceStarted := time.Now()
			surfaceTable := *options.Marking.SurfaceTable
			sourceLog.Infof("Reading marking elevation surfaces: surface_table=%s", surfaceTable.Name)
			surfaces, err = load(ctx, surfaceTable, nil, readOptions)
			if err != nil {
				return nil, nil, fmt.Errorf("load marking surface table %s: %w", surfaceTable.Name, err)
			}
			count := 0
			if surfaces != nil {
				count = len(surfaces.Features)
			}
			sourceLog.Infof("Marking elevation surfaces read: features=%d elapsed=%s", count, time.Since(surfaceStarted).Round(time.Millisecond))
		}
		p := options.Posts
		materials, overrides := roadMaterialOptionsFromConfig(options)
		buildStarted := time.Now()
		sourceLog.Infof("Building road models: target_tiles=%d", len(hashes))
		sourceDir := source.ID
		sourceOutput := filepath.Join(stagingDir, sourceDir)
		buildOptions := barrierSubtypeOptions(options)
		buildOptions.SourceTable = source.Table.Name
		if layout != nil {
			buildOptions.OnSkippedRoadMarkSurface = layout.onSkippedRoadMarkSurface
		}
		if source.Table.Schema != "" {
			buildOptions.SourceTable = source.Table.Schema + "." + source.Table.Name
		}
		buildOptions.BuildType, buildOptions.OutputDir = road.BuildType(options.BuildType), sourceOutput
		buildOptions.Geohashes, buildOptions.ModelsOnly, buildOptions.IntersectBound = hashes, true, &bounds
		buildOptions.TexturePath, buildOptions.Materials, buildOptions.MaterialOverrides = options.TexturePath, materials, overrides
		buildOptions.Posts = roadcommon.GuardrailPostOptions{Diameter: p.Diameter, TopAboveBoardCenter: p.TopAboveBoardCenter, Height: p.Height, Spacing: p.Spacing, LateralOffset: p.LateralOffset, RadialSegments: p.RadialSegments}
		buildOptions.Marking = roadMarkingOptionsFromConfig(options.Marking)
		result, err := road.BuildRoadModelSlices(ctx, road.RoadModelInput{Features: collection, Centerlines: centerlines, Surfaces: surfaces}, buildOptions)
		if err != nil {
			return nil, nil, fmt.Errorf("generate %s geometry: %w", source.Table.Name, err)
		}
		var glbBytes int64
		sourceLeaves := make(map[string]*TileNode, len(result.Tiles))
		for _, built := range result.Tiles {
			glbBytes += int64(built.GLBBytes)
			leaf, ok := byHash[built.Geohash]
			if !ok {
				return nil, nil, fmt.Errorf("generator returned non-database leaf %s", built.Geohash)
			}
			relative := geohashOutputPath(tileModelRootDir, built.Geohash, filepath.Base(built.GLBPath))
			destination := filepath.Join(sourceOutput, filepath.FromSlash(relative))
			if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
				return nil, nil, err
			}
			if err := os.Rename(built.GLBPath, destination); err != nil {
				return nil, nil, fmt.Errorf("move road model to %s: %w", destination, err)
			}
			if err := os.Remove(filepath.Dir(built.GLBPath)); err != nil {
				return nil, nil, fmt.Errorf("remove flat road tile directory: %w", err)
			}
			node := nodes[built.Geohash]
			if node == nil {
				node = &TileNode{Geohash: leaf.Geohash, Level: leaf.Level, Refine: "ADD"}
				nodes[built.Geohash] = node
			}
			if layout != nil {
				chain := buildGeneratedRoadLODChain(relative, built.Box, built.Transform, levels, built.Geohash, i)
				sourceLeaves[built.Geohash] = &TileNode{Geohash: leaf.Geohash, Level: leaf.Level, Refine: "ADD", Children: []*TileNode{chain}}
			} else {
				chain := buildGeneratedRoadLODChain(relative, built.Box, built.Transform, levels, built.Geohash, i)
				rebaseTileContentURIs(chain, sourceDir)
				node.Children = append(node.Children, chain)
			}
		}
		if layout != nil && len(sourceLeaves) > 0 {
			root := buildGeohashHierarchy(sourceLeaves, roadGeometricErrorBase(levels))
			sourceTileset := *layout.tileset
			sourceTileset.Root = root
			count, err := writeExternalTilesetsMatching(&sourceTileset, sourceOutput, layout.timestamp, func(node *TileNode) bool {
				// Adaptive leaves can end before the configured split level.
				return node.Level == layout.splitLevel || (node.Level < layout.splitLevel &&
					len(node.Children) == 1 && node.Children[0].Content != nil && strings.Contains(node.Children[0].Geohash, "#"))
			})
			if err != nil {
				return nil, nil, fmt.Errorf("write road subtilesets for %s: %w", source.Table.Name, err)
			}
			rebaseTileContentURIs(root, sourceDir)
			layout.children = append(layout.children, root.Children...)
			layout.count += count
		}
		outputs = append(outputs, GeneratedRoadOutput{SourceID: source.ID, Table: source.Table.Name, BuildType: options.BuildType, Tiles: len(result.Tiles), SourceInstances: result.SourceInstances, GLBBytes: glbBytes})
		sourceLog.Infof("Road source complete: written_tiles=%d/%d source_instances=%d glb_bytes=%d build_elapsed=%s total_elapsed=%s",
			len(result.Tiles), len(hashes), result.SourceInstances, glbBytes,
			time.Since(buildStarted).Round(time.Millisecond), time.Since(sourceStarted).Round(time.Millisecond))
	}
	if err = ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err = publishRoadModelDirectories(outputDirectory, stagingDir); err != nil {
		return nil, nil, err
	}
	log.Infof("Road model generation complete: sources_with_data=%d/%d populated_leaves=%d/%d elapsed=%s",
		len(outputs), len(sources), len(nodes), len(hashes), time.Since(started).Round(time.Millisecond))
	return nodes, outputs, nil
}

func roadMarkingOptionsFromConfig(marking config.GeneratedRoadMarkingConfig) road.RoadMarkingOptions {
	return road.RoadMarkingOptions{
		Width: marking.Width, Height: marking.Height, WidthField: marking.WidthField,
		ColorField: marking.ColorField, DashPatternField: marking.DashPatternField,
		StartOffsetField: marking.StartOffsetField, RoadIDField: marking.RoadIDField,
	}
}

const roadModelDirectoryMarker = ".road-model-source"

func isRoadModelDirectory(outputDir, name string) bool {
	if name == "road-models" {
		return true
	}
	if suffix, ok := strings.CutPrefix(name, "source-"); ok {
		index, err := strconv.Atoi(suffix)
		if err == nil && index >= 0 && strconv.Itoa(index) == suffix {
			return true
		}
	}
	marker, err := os.Lstat(filepath.Join(outputDir, name, roadModelDirectoryMarker))
	return err == nil && marker.Mode().IsRegular()
}

// Remove the last build's directories from the published path before installing
// the new ones. Keep them available to restore if a directory move fails.
func publishRoadModelDirectories(outputDir, stagingDir string) (resultErr error) {
	oldEntries, err := os.ReadDir(outputDir)
	if err != nil {
		return err
	}
	newEntries, err := os.ReadDir(stagingDir)
	if err != nil {
		return err
	}
	// Mark generated folders so later builds can retire renamed or removed sources.
	for _, entry := range newEntries {
		if err := os.WriteFile(filepath.Join(stagingDir, entry.Name(), roadModelDirectoryMarker), nil, 0644); err != nil {
			return fmt.Errorf("mark road model directory %s: %w", entry.Name(), err)
		}
	}
	backupDir, err := os.MkdirTemp(outputDir, ".road-backup-")
	if err != nil {
		return err
	}
	var moved, published []string
	defer func() {
		if resultErr != nil {
			var rollbackErr error
			for _, name := range published {
				rollbackErr = errors.Join(rollbackErr, os.RemoveAll(filepath.Join(outputDir, name)))
			}
			for _, name := range moved {
				rollbackErr = errors.Join(rollbackErr, os.Rename(filepath.Join(backupDir, name), filepath.Join(outputDir, name)))
			}
			if rollbackErr != nil {
				resultErr = errors.Join(resultErr, fmt.Errorf("restore road models from %s: %w", backupDir, rollbackErr))
				return
			}
		}
		if err := os.RemoveAll(backupDir); err != nil {
			log.Warnf("Remove previous road model output %s: %v", backupDir, err)
		}
	}()
	for _, entry := range oldEntries {
		name := entry.Name()
		if !entry.IsDir() || !isRoadModelDirectory(outputDir, name) {
			continue
		}
		if err := os.Rename(filepath.Join(outputDir, name), filepath.Join(backupDir, name)); err != nil {
			return fmt.Errorf("retire previous road model directory %s: %w", name, err)
		}
		moved = append(moved, name)
	}
	for _, entry := range newEntries {
		name := entry.Name()
		dest := filepath.Join(outputDir, name)
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return fmt.Errorf("check road model destination %s: %w", name, err)
			}
			return fmt.Errorf("publish road model directory %s: destination already exists", name)
		}
		if err := os.Rename(filepath.Join(stagingDir, name), dest); err != nil {
			return fmt.Errorf("publish road model directory %s: %w", name, err)
		}
		published = append(published, name)
	}
	log.Infof("Road model output replaced: removed_dirs=%d written_dirs=%d", len(moved), len(published))
	return nil
}

// Transform the center as a point and the half axes as vectors into ECEF.
func roadWorldBox(box [12]float64, m [16]float64) (world [12]float64) {
	for part := 0; part < 4; part++ {
		for axis := 0; axis < 3; axis++ {
			world[part*3+axis] = m[axis]*box[part*3] + m[4+axis]*box[part*3+1] + m[8+axis]*box[part*3+2]
			if part == 0 {
				world[axis] += m[12+axis]
			}
		}
	}
	return
}

// Quote schema, table and column names independently for all road database queries.
func roadSourceRelation(table config.TableConfig) (name, geometry, primaryKey string, err error) {
	if table.Name == "" {
		return "", "", "", fmt.Errorf("road table name is empty")
	}
	if strings.Contains(table.Name, ".") {
		parts := strings.Split(table.Name, ".")
		if len(parts) != 2 || table.Schema != "" {
			return "", "", "", fmt.Errorf("use separate schema and table name")
		}
		table.Schema, table.Name = parts[0], parts[1]
	}
	name = quoteIdentifier(table.Name)
	if table.Schema != "" {
		name = quoteIdentifier(table.Schema) + "." + name
	}
	geometry, primaryKey = table.GeometryField, table.PrimaryKey
	if geometry == "" {
		geometry = "geom"
	}
	if primaryKey == "" {
		primaryKey = "id"
	}
	return
}

func barrierSubtypeOptions(source *config.GeneratedRoadConfig) road.RoadModelOptions {
	var profiles map[string]road.BarrierSweepProfile
	if len(source.BarrierSweeps) > 0 {
		profiles = make(map[string]road.BarrierSweepProfile, len(source.BarrierSweeps))
		for kind, profile := range source.BarrierSweeps {
			profiles[kind] = road.BarrierSweepProfile{Width: profile.Width, Height: profile.Height}
		}
	}
	var antiGlare map[string]road.AntiGlareTemplateOptions
	if len(source.AntiGlareTemplates) > 0 {
		antiGlare = make(map[string]road.AntiGlareTemplateOptions, len(source.AntiGlareTemplates))
		for kind, tmpl := range source.AntiGlareTemplates {
			antiGlare[kind] = road.AntiGlareTemplateOptions{
				ModelPath:   tmpl.ModelPath,
				Spacing:     tmpl.Spacing,
				StartOffset: tmpl.StartOffset,
				YawDeg:      tmpl.YawDeg,
			}
		}
	}
	return road.RoadModelOptions{
		WaveSubtype: source.WaveSubtype, WaveSubtypeField: source.WaveSubtypeField, WaveSubtypeMapping: source.WaveSubtypeMapping,
		WaveBoardTemplates: source.WaveBoardTemplates, WavePostTemplates: source.WavePostTemplates, NewJerseyTemplates: source.NewJerseyTemplates,
		AntiGlareTemplates: antiGlare, BarrierSweeps: profiles,
	}
}

// Use identical business category selection for refinement and mesh generation.
func roadSourceFilter(options *config.GeneratedRoadConfig) (string, []any, error) {
	predicate := ""
	args := []any{}
	if options == nil {
		return predicate, args, nil
	}
	if options.FilterField != "" {
		if len(options.FilterValues) == 0 {
			return "", nil, fmt.Errorf("road filterField requires filterValues")
		}
		predicate += " AND t." + quoteIdentifier(options.FilterField) + "::text IN ?"
		args = append(args, options.FilterValues)
	} else if len(options.FilterValues) > 0 {
		return "", nil, fmt.Errorf("road filterValues require filterField")
	}
	if len(options.WaveSubtypeMapping) > 0 {
		if options.WaveSubtypeField == "" {
			return "", nil, fmt.Errorf("waveSubtypeMapping requires waveSubtypeField")
		}
		keys := make([]string, 0, len(options.WaveSubtypeMapping))
		for key := range options.WaveSubtypeMapping {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		predicate += " AND t." + quoteIdentifier(options.WaveSubtypeField) + "::text IN ?"
		args = append(args, keys)
	}
	return predicate, args, nil
}

// Bind the project envelope, category values and native primary-key cursor on every page.
func roadFeatureQuery(table config.TableConfig, options *config.GeneratedRoadConfig, readOptions roadFeatureReadOptions, cursor any) (string, []any, error) {
	name, geometry, pk, err := roadSourceRelation(table)
	if err != nil {
		return "", nil, err
	}
	filter, filterArgs, err := roadSourceFilter(options)
	if err != nil {
		return "", nil, err
	}
	b := readOptions.Bound
	if !(b[0] >= -180 && b[2] <= 180 && b[1] >= -90 && b[3] <= 90 && b[0] < b[2] && b[1] < b[3]) {
		return "", nil, fmt.Errorf("road query requires a valid WGS84 bound")
	}
	batchSize := readOptions.BatchSize
	if batchSize == 0 {
		batchSize = defaultRoadFeatureBatchSize
	}
	if batchSize < 0 {
		return "", nil, fmt.Errorf("road query batchSize must be positive")
	}
	query := fmt.Sprintf(`SELECT ST_AsGeoJSON(ST_Transform(t.%s,4326)) AS geometry, (to_jsonb(t)-?)::text AS properties, t.%s AS cursor_key FROM %s AS t WHERE t.%s IS NOT NULL AND ST_Intersects(ST_Transform(t.%s,4326), ST_MakeEnvelope(?, ?, ?, ?,4326))`, quoteIdentifier(geometry), quoteIdentifier(pk), name, quoteIdentifier(geometry), quoteIdentifier(geometry))
	args := []any{geometry, b[0], b[1], b[2], b[3]}
	query += filter
	args = append(args, filterArgs...)
	if cursor != nil {
		query += " AND t." + quoteIdentifier(pk) + " > ?"
		args = append(args, cursor)
	}
	query += " ORDER BY t." + quoteIdentifier(pk) + " ASC LIMIT ?"
	return query, append(args, batchSize), nil
}

// Read bounded source geometry in keyset batches, retaining Z and exact business IDs.
// Only one query batch is buffered; the selected features remain available for mesh building.
func readRoadFeatureCollection(ctx context.Context, db *gorm.DB, table config.TableConfig, options *config.GeneratedRoadConfig, readOptions roadFeatureReadOptions) (*geojson.FeatureCollection, error) {
	if ctx == nil || db == nil {
		return nil, fmt.Errorf("road feature reader requires context and database")
	}
	if readOptions.BatchSize == 0 {
		readOptions.BatchSize = defaultRoadFeatureBatchSize
	}
	pk := table.PrimaryKey
	if pk == "" {
		pk = "id"
	}
	fc := &geojson.FeatureCollection{}
	var cursor any
	started := time.Now()
	lastProgress := started
	batches := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		query, args, err := roadFeatureQuery(table, options, readOptions, cursor)
		if err != nil {
			return nil, err
		}
		// Scan one limited page, releasing its SQL rows before the next query/mesh stage.
		// A map retains the driver's primary-key type (not JSON float64) for native ordering.
		var batch []map[string]any
		if err = db.WithContext(ctx).Raw(query, args...).Scan(&batch).Error; err != nil {
			return nil, fmt.Errorf("read road source %s batch: %w", table.Name, err)
		}
		for _, row := range batch {
			if err = ctx.Err(); err != nil {
				return nil, err
			}
			key := row["cursor_key"]
			if key == nil {
				return nil, fmt.Errorf("road source %s requires a non-null primary key %s", table.Name, pk)
			}
			geometry, err := roadFeatureText(row["geometry"])
			if err != nil {
				return nil, err
			}
			properties, err := roadFeatureText(row["properties"])
			if err != nil {
				return nil, err
			}
			var g geom.T
			if err = geojson.Unmarshal([]byte(geometry), &g); err != nil {
				return nil, fmt.Errorf("road source %s geometry: %w", table.Name, err)
			}
			var fields map[string]any
			decoder := json.NewDecoder(bytes.NewBufferString(properties))
			decoder.UseNumber()
			if err = decoder.Decode(&fields); err != nil {
				return nil, err
			}
			id, ok := fields[pk]
			if !ok || id == nil {
				return nil, fmt.Errorf("road source %s requires primary key %s", table.Name, pk)
			}
			fields["id"] = fmt.Sprint(id)
			fc.Features = append(fc.Features, &geojson.Feature{Geometry: g, Properties: fields})
			cursor = key
		}
		if len(batch) > 0 {
			batches++
		}
		done := len(batch) < readOptions.BatchSize
		now := time.Now()
		if done || batches == 1 || now.Sub(lastProgress) >= 2*time.Second {
			log.Infof("Road source read progress: table=%s schema=%q batches=%d features=%d done=%t elapsed=%s",
				table.Name, table.Schema, batches, len(fc.Features), done, now.Sub(started).Round(time.Millisecond))
			lastProgress = now
		}
		if done {
			return fc, nil
		}
	}
}

// Accept text values returned by either the PostgreSQL driver or GORM's map scanner.
func roadFeatureText(value any) (string, error) {
	switch text := value.(type) {
	case string:
		return text, nil
	case []byte:
		return string(text), nil
	default:
		return "", fmt.Errorf("expected road geometry/properties text, got %T", value)
	}
}

// Re-refine before a complete road export because upstream edits can alter a chain.
func regenerateRoadAwareTileset(configName, partitionTable, folder string, table GeoTable) (bool, error) {
	sources, err := roadModelSources(table)
	if err != nil {
		return false, err
	}
	if len(sources) == 0 {
		return false, nil
	}
	dbc := pg.GetConn(configName)
	if dbc == nil {
		return true, fmt.Errorf("road generation database connection is empty")
	}
	bound := config.Instance().Bound
	if err = InitTileSetTables(dbc.DB, bound); err != nil {
		return true, err
	}
	if err = RefineUntilStable(dbc.DB, bound, folder); err != nil {
		return true, err
	}
	_, err = GenerateAllGeoHashTile(configName, partitionTable, folder, bound)
	return true, err
}

// Convert configuration maps without coupling the config package to the road generator.
func roadMaterialOptionsFromConfig(options *config.GeneratedRoadConfig) (map[string]road.RoadMaterialOptions, map[string]map[string]road.RoadMaterialOptions) {
	convert := func(input map[string]config.GeneratedRoadMaterialConfig) map[string]road.RoadMaterialOptions {
		if input == nil {
			return nil
		}
		result := make(map[string]road.RoadMaterialOptions, len(input))
		for part, value := range input {
			result[part] = road.RoadMaterialOptions{TexturePath: value.TexturePath, Color: value.Color}
		}
		return result
	}
	defaults := convert(options.Materials)
	var overrides map[string]map[string]road.RoadMaterialOptions
	if options.MaterialOverrides != nil {
		overrides = make(map[string]map[string]road.RoadMaterialOptions, len(options.MaterialOverrides))
		for subtype, values := range options.MaterialOverrides {
			overrides[subtype] = convert(values)
		}
	}
	return defaults, overrides
}
