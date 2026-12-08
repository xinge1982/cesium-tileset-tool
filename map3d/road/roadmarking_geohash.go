package road

import (
	"context"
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
	lines, err := RoadMarkingFeaturesFromGeoJSON(markings, opt)
	if err != nil {
		return nil, err
	}
	if opt.IntersectBound != nil {
		selected := lines[:0]
		for _, line := range lines {
			if roadGeometryIntersectsBound(line.Geom, *opt.IntersectBound) {
				selected = append(selected, line)
			}
		}
		lines = selected
	}
	if len(lines) == 0 {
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
	plugin, ok := builder.registry.Line(BuildTypeRoadMarking)
	if !ok {
		return nil, fmt.Errorf("road_marking plugin is not registered")
	}
	features := make([]SurfaceFeature, len(lines))
	sourceMeshes := make([][]common.RoadSurfaceMesh, len(lines))
	lastProgress := time.Now()
	meshCount := 0
	for i, line := range lines {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		features[i] = SurfaceFeature{FeatureInput: line.FeatureInput, Material: line.Material}
		primitives, err := plugin.BuildLine(runtime, line)
		if err != nil {
			return nil, fmt.Errorf("build marking %d: %w", i, err)
		}
		for _, primitive := range primitives {
			batch, _, ok, err := readPrimitiveIntoBatch(doc, primitive)
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, fmt.Errorf("invalid marking primitive %d", i)
			}
			sourceMeshes[i] = append(sourceMeshes[i], common.RoadSurfaceMesh{
				Positions: batch.pos, Normals: batch.normals, UVs: batch.uv, Indices: batch.indices,
			})
			meshCount++
		}
		if now := time.Now(); i+1 == len(lines) || now.Sub(lastProgress) >= 500*time.Millisecond {
			log.Infof("Road marking mesh progress: features=%d/%d", i+1, len(lines))
			lastProgress = now
		}
	}
	if meshCount == 0 && opt.ModelsOnly {
		return &RoadSurfaceGeohashResult{}, nil
	}
	return writeRoadGeohashSlices(builder, features, sourceMeshes, RoadSurfaceGeohashOptions{
		OutputDir: opt.OutputDir, Geohashes: opt.Geohashes, ModelsOnly: opt.ModelsOnly,
	}, precision, len(builder.centerlines), "marking.glb")
}
