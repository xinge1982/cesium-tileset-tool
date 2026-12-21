package road

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"cesium-tileset-tool/map3d/road/common"

	"github.com/qmuntal/gltf"
	log "github.com/sirupsen/logrus"
	"github.com/twpayne/go-geom/encoding/geojson"
)

const DefaultRoadMarkingWidth = 0.15

// RoadMarkingOptions maps database fields onto the line marking builder.
type RoadMarkingOptions struct {
	Width, Height    float32
	WidthField       string
	ColorField       string
	DashPatternField string
	StartOffsetField string
	RoadIDField      string
}

func (o RoadMarkingOptions) Validate() error {
	for _, dimension := range []struct {
		name  string
		value float32
	}{{"width", o.Width}, {"height", o.Height}} {
		if dimension.value < 0 || math.IsNaN(float64(dimension.value)) || math.IsInf(float64(dimension.value), 0) {
			return fmt.Errorf("marking %s must be finite and non-negative", dimension.name)
		}
	}
	return nil
}

func (o RoadMarkingOptions) WidthFields() []string {
	if o.WidthField != "" {
		return []string{o.WidthField}
	}
	return []string{"width", "bxkd"}
}

// Convert complete source lines before any Geohash clipping to preserve dash phase.
func RoadMarkingFeaturesFromGeoJSON(fc *geojson.FeatureCollection, opt RoadModelOptions) ([]LineFeature, error) {
	if err := opt.Marking.Validate(); err != nil {
		return nil, err
	}
	if err := validateRoadModelGeometry(fc, false); err != nil {
		return nil, err
	}
	materials := make(map[string]MaterialSet, 2)
	for _, kind := range []string{"road_marking_solid", "road_marking_dashed"} {
		material, err := ResolveRoadMaterials(BuildTypeRoadMarking, kind, opt.TexturePath, opt.Materials, opt.MaterialOverrides)
		if err != nil {
			return nil, err
		}
		materials[kind] = material
	}
	widthFields := opt.Marking.WidthFields()
	roadIDFields := []string{"ldid", "road_id"}
	if opt.Marking.RoadIDField != "" {
		roadIDFields = []string{opt.Marking.RoadIDField}
	}
	features := make([]LineFeature, 0, len(fc.Features))
	for _, f := range fc.Features {
		fields := featureFieldsFromGeoJSON(f.Properties)
		value := func(configured string, defaults ...string) string {
			keys := defaults
			if configured != "" {
				keys = []string{configured}
			}
			for _, key := range keys {
				if v := strings.TrimSpace(featureFieldString(fields, key)); v != "" {
					return v
				}
			}
			return ""
		}
		width := opt.Marking.Width
		if width == 0 {
			width = DefaultRoadMarkingWidth
		}
		for _, key := range widthFields {
			v := featureFieldFloat32(fields, key)
			if v > 0 && !math.IsInf(float64(v), 0) {
				width = v
				break
			}
		}
		pattern := value(opt.Marking.DashPatternField, "dash_pattern", "bxbl")
		kind := "road_marking_solid"
		if dash, gap, ok := common.ParseDashPattern(pattern); ok && !math.IsInf(dash+gap, 0) {
			if gap > 0 {
				kind = "road_marking_dashed"
			}
		} else {
			pattern = ""
		}
		color := value(opt.Marking.ColorField, "color", "ys")
		if color == "" {
			color = "#FFFFFF"
		}
		material := materials[kind]
		if material.Top.Mode == "" {
			material.Top = MaterialRef{Color: color, Mode: MaterialModeColor, DoubleSided: true}
		}
		fields["bxbl"] = pattern
		var roadID int64
		for _, key := range roadIDFields {
			if roadID = featureFieldInt64(fields, key); roadID != 0 {
				break
			}
		}
		fields["ldid"] = roadID
		fields["startoffset"] = value(opt.Marking.StartOffsetField, "startoffset")
		fields["width"] = width
		row := featureFieldsFromGeoJSON(f.Properties)
		row["type"] = kind
		features = append(features, LineFeature{
			FeatureInput: FeatureInput{BuildType: BuildTypeRoadMarking, Geom: f.Geometry, Fields: fields, Features: []FeatureFields{row}},
			Width:        width, Height: opt.Marking.Height, Material: material,
			UV: UVOptions{Mapping: UVMappingStrip, RepeatX: 1, RepeatY: 1},
		})
	}
	return features, nil
}

func roadMarkSurfaceFeaturesFromGeoJSON(fc *geojson.FeatureCollection, opt RoadModelOptions) ([]SurfaceFeature, error) {
	if err := validateRoadModelGeometry(fc, true); err != nil {
		return nil, err
	}
	kind := string(BuildTypeRoadMarkSurface)
	material, err := ResolveRoadMaterials(BuildTypeRoadMarkSurface, kind, opt.TexturePath, opt.Materials, opt.MaterialOverrides)
	if err != nil {
		return nil, err
	}
	features := make([]SurfaceFeature, 0, len(fc.Features))
	for _, f := range fc.Features {
		row := featureFieldsFromGeoJSON(f.Properties)
		row["type"] = kind
		fields := featureFieldsFromGeoJSON(f.Properties)
		fields["feature_type"] = "mark_surface"
		roadIDField := opt.Marking.RoadIDField
		if roadIDField == "" {
			roadIDField = "road_id"
			if featureFieldInt64(fields, roadIDField) == 0 {
				roadIDField = "ldid"
			}
		}
		fields["road_id"] = featureFieldInt64(fields, roadIDField)

		featureMaterial := material
		if featureMaterial.Top.Mode == "" {
			featureMaterial.Top = MaterialRef{Name: "road-mark-surface", Color: roadMarkColor(fields, opt.Marking.ColorField), Mode: MaterialModeColor, DoubleSided: true}
		}
		features = append(features, SurfaceFeature{
			FeatureInput: FeatureInput{BuildType: BuildTypeRoadMarkSurface, Geom: f.Geometry, Fields: fields, Features: []FeatureFields{row}},
			Material:     featureMaterial,
			UV:           UVOptions{Mapping: UVMappingPlanar, RepeatX: 1, RepeatY: 1},
		})
	}
	return features, nil
}

func roadMarkColor(fields FeatureFields, colorField string) string {
	if colorField == "" {
		colorField = "color"
	}
	if color := strings.TrimSpace(featureFieldString(fields, colorField)); strings.HasPrefix(color, "#") {
		return color
	}
	switch featureFieldInt64(fields, colorField) {
	case 1:
		return "#FF0000"
	case 2:
		return "#87CEEB"
	case 3:
		return "#FFFF00"
	case 4:
		return "#00FF00"
	case 5:
		return "#996600"
	case 6:
		return "#FF681F"
	case 7:
		return "#FFC0CB"
	case 8:
		return "#000000"
	case 9:
		return "#FFFFFF"
	default:
		if colorField == "color" {
			if color := strings.TrimSpace(featureFieldString(fields, "ys")); strings.HasPrefix(color, "#") {
				return color
			}
		}
		return "#FFFFFF"
	}
}

func buildRoadMarkingGeohashSlices(ctx context.Context, input RoadModelInput, opt RoadModelOptions) (*RoadSurfaceGeohashResult, error) {
	precision := opt.Precision
	if precision == 0 {
		precision = 6
	}
	if opt.OutputDir == "" || (opt.Geohashes == nil && (precision < 4 || precision > 7)) {
		return nil, fmt.Errorf("marking generation requires output directory and precision 4..7")
	}
	markings := input.Features
	if opt.Bound != "" {
		bound, err := ParseRoadSurfaceBound(opt.Bound)
		if err != nil {
			return nil, err
		}
		markings = FilterRoadSurfaceInputBound(markings, bound)
	}
	var features []SurfaceFeature
	var lines []LineFeature
	var err error
	glbName := "marking.glb"
	if opt.BuildType == BuildTypeRoadMarkSurface {
		features, err = roadMarkSurfaceFeaturesFromGeoJSON(markings, opt)
		glbName = "mark-surface.glb"
	} else {
		lines, err = RoadMarkingFeaturesFromGeoJSON(markings, opt)
		features = make([]SurfaceFeature, len(lines))
		for i, line := range lines {
			features[i] = SurfaceFeature{FeatureInput: line.FeatureInput, Material: line.Material}
		}
	}
	if err != nil {
		return nil, err
	}
	selected := make([]int, 0, len(features))
	for i, feature := range features {
		if opt.IntersectBound == nil || roadGeometryIntersectsBound(feature.Geom, *opt.IntersectBound) {
			selected = append(selected, i)
		}
	}
	if len(selected) == 0 {
		if opt.ModelsOnly {
			return &RoadSurfaceGeohashResult{}, nil
		}
		return nil, fmt.Errorf("no marking features in output range")
	}
	base, region, err := calcTileContextFromFeatureCollection(markings)
	if err != nil {
		return nil, err
	}
	options := DefaultBuildOptions()
	if opt.BuildOptions != nil {
		options = *opt.BuildOptions
	}
	options.UseInputCenterline = input.Centerlines != nil
	builder, err := NewRoadTileBuilder(TileContext{TileID: "road-marking-geohash-source", Region: region, BasePoint: base, SRID: 4326, UseENU: true}, &options)
	if err != nil {
		return nil, err
	}
	builder.AddCenterlineFeatures(RoadCenterlineFeaturesFromGeoJSON(input.Centerlines)...)
	doc := gltf.NewDocument()
	runtime, err := builder.newRuntime(doc)
	if err != nil {
		return nil, err
	}
	if err := builder.preloadCenterlines(runtime); err != nil {
		return nil, err
	}
	if input.Surfaces != nil && len(input.Surfaces.Features) > 0 {
		if err := validateRoadModelGeometry(input.Surfaces, true); err != nil {
			return nil, err
		}
		for _, surface := range RoadSurfaceFeaturesFromGeoJSON(input.Surfaces, "") {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			rings, err := runtime.Coordinates.ToLocalSurface(surface)
			if err != nil {
				return nil, err
			}
			meshes, err := runtime.Meshes.BuildRoadSurfaceMeshes(surface, rings)
			if err != nil {
				return nil, err
			}
			roadID := featureFieldInt64(surface.Fields, "road_id")
			for _, mesh := range meshes {
				runtime.Projector.AddRoadSurface(roadID, mesh.Positions, mesh.Indices)
			}
		}
	} else {
		runtime.Meshes = NewSurfaceBuilder(doc, runtime.Materials, runtime.Metadata, nil, builder.resolveLineProjectionMode(), builder.resolveLineSampleStep())
	}
	var build func(int) ([]*gltf.Primitive, error)
	surface := opt.BuildType == BuildTypeRoadMarkSurface
	if surface {
		plugin, ok := builder.registry.Surface(opt.BuildType)
		if !ok {
			return nil, fmt.Errorf("%s plugin is not registered", opt.BuildType)
		}
		build = func(i int) ([]*gltf.Primitive, error) {
			return plugin.BuildSurface(runtime, features[i])
		}
	} else {
		plugin, ok := builder.registry.Line(opt.BuildType)
		if !ok {
			return nil, fmt.Errorf("%s plugin is not registered", opt.BuildType)
		}
		build = func(i int) ([]*gltf.Primitive, error) {
			return plugin.BuildLine(runtime, lines[i])
		}
	}
	sourceMeshes := make([][]common.RoadSurfaceMesh, len(features))
	lastProgress := time.Now()
	meshCount := 0
	for done, i := range selected {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		primitives, err := build(i)
		if err != nil && (!surface || !errors.Is(err, common.ErrInvalidRoadMarkSurfaceMesh)) {
			return nil, fmt.Errorf("build marking %d: %w", i, err)
		}
		if err == nil {
			sourceMeshes[i], err = readMarkingSourceMeshes(doc, primitives, surface)
		}
		if err != nil {
			if !surface {
				return nil, fmt.Errorf("read marking %d: %w", i, err)
			}
			skipped := SkippedRoadMarkSurface{
				SourceTable: opt.SourceTable, FeatureID: fmt.Sprint(features[i].Fields["id"]), Reason: err.Error(),
			}
			log.WithFields(log.Fields{
				"source_table": skipped.SourceTable,
				"feature_id":   skipped.FeatureID,
			}).WithError(err).Warn("Skipping road marking surface with invalid triangle mesh")
			if opt.OnSkippedRoadMarkSurface != nil {
				opt.OnSkippedRoadMarkSurface(skipped)
			}
		}
		meshCount += len(sourceMeshes[i])
		if now := time.Now(); done+1 == len(selected) || now.Sub(lastProgress) >= 500*time.Millisecond {
			log.Infof("Road marking mesh progress: build_type=%s features=%d/%d", opt.BuildType, done+1, len(selected))
			lastProgress = now
		}
	}
	if meshCount == 0 && opt.ModelsOnly {
		return &RoadSurfaceGeohashResult{}, nil
	}
	return writeRoadGeohashSlices(builder, features, sourceMeshes, RoadSurfaceGeohashOptions{
		OutputDir: opt.OutputDir, Geohashes: opt.Geohashes, ModelsOnly: opt.ModelsOnly,
	}, precision, len(builder.centerlines), glbName)
}

func readMarkingSourceMeshes(doc *gltf.Document, primitives []*gltf.Primitive, surface bool) ([]common.RoadSurfaceMesh, error) {
	meshes := make([]common.RoadSurfaceMesh, 0, len(primitives))
	for _, primitive := range primitives {
		batch, _, ok, err := readPrimitiveIntoBatch(doc, primitive)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("invalid marking primitive")
		}
		mesh := common.RoadSurfaceMesh{
			Positions: batch.pos, Normals: batch.normals, UVs: batch.uv, Indices: batch.indices,
		}
		if surface {
			if err := mesh.Validate(); err != nil {
				return nil, err
			}
			if roadSliceMeshArea(mesh) <= 0 {
				return nil, fmt.Errorf("marking mesh has no positive projected triangle area")
			}
		}
		meshes = append(meshes, mesh)
	}
	return meshes, nil
}
