package road

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"

	"cesium-tileset-tool/map3d/road/common"
	"github.com/twpayne/go-geom"
	"github.com/twpayne/go-geom/encoding/geojson"
)

// Supply original WGS84 geometries and business properties, not model paths.
// Barrier input must include the complete chain context before Bound filtering.
type RoadModelInput struct {
	Features    *geojson.FeatureCollection
	Centerlines *geojson.FeatureCollection
	Surfaces    *geojson.FeatureCollection // Optional elevation reference for markings.
}

// SkippedRoadMarkSurface describes a database feature whose mesh could not be used.
type SkippedRoadMarkSurface struct {
	SourceTable string `json:"sourceTable"`
	FeatureID   string `json:"featureId"`
	Reason      string `json:"reason"`
}

// Select a road generator independently of pre-existing device/building GLBs.
// Bound retains contained features; IntersectBound selects crossings after chain preparation.
// Geohashes with ModelsOnly let the traffic exporter own the adaptive hierarchy.
type RoadModelOptions struct {
	// Select intersecting original features without clipping their geometry.
	IntersectBound *[4]float64

	// SourceTable identifies the database source in feature-level warnings.
	SourceTable string
	// OnSkippedRoadMarkSurface reports a discard as soon as it occurs.
	OnSkippedRoadMarkSurface func(SkippedRoadMarkSurface)

	BuildType          BuildType
	OutputDir          string
	Precision          int
	Geohashes          []string
	ModelsOnly         bool
	Bound              string
	TexturePath        string
	Materials          map[string]RoadMaterialOptions
	MaterialOverrides  map[string]map[string]RoadMaterialOptions
	WaveSubtype        string
	WaveSubtypeField   string
	WaveSubtypeMapping map[string]string
	WaveBoardTemplates map[string]string
	WavePostTemplates  map[string]string
	NewJerseyTemplates map[string]string
	AntiGlareTemplates map[string]AntiGlareTemplateOptions
	BarrierSweeps      map[string]BarrierSweepProfile
	Posts              common.GuardrailPostOptions
	Chains             common.SidewallChainOptions
	BuildOptions       *BuildOptions
	Marking            RoadMarkingOptions
}

// AntiGlareTemplateOptions configures a single anti-glare board GLB template placed along a line.
// Spacing and StartOffset are in metres; YawDeg rotates each board around the vertical axis.
type AntiGlareTemplateOptions struct {
	ModelPath   string
	Spacing     float32
	StartOffset float32
	YawDeg      float32
}

// Return generated GLB leaves, optionally with a standalone tileset.
// With ModelsOnly, use each tile Box/Transform; TilesetPath and WorldBox stay empty.
type RoadModelResult struct {
	TilesetPath     string
	Tiles           []RoadSurfaceGeohashTile
	WorldBox        [12]float64
	GeometricError  float64
	SourceInstances int
}

// Generate road geometry and cut it into GLBs during tileset production.
// New road facility types can be dispatched here without changing model loaders.
func BuildRoadModelSlices(ctx context.Context, input RoadModelInput, opt RoadModelOptions) (*RoadModelResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("road generation context is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if input.Features == nil || len(input.Features.Features) == 0 {
		return nil, fmt.Errorf("road generation requires source features")
	}
	var path string
	var tiles []RoadSurfaceGeohashTile
	instances := 0
	switch opt.BuildType {
	case BuildTypeRoadSurface:
		if err := validateRoadModelGeometry(input.Features, true); err != nil {
			return nil, err
		}
		result, err := BuildRoadSurfaceGeohashSlices(input.Features, input.Centerlines, RoadSurfaceGeohashOptions{OutputDir: opt.OutputDir, Precision: opt.Precision, Geohashes: opt.Geohashes, ModelsOnly: opt.ModelsOnly, IntersectBound: opt.IntersectBound, Bound: opt.Bound, TexturePath: opt.TexturePath, Materials: opt.Materials, MaterialOverrides: opt.MaterialOverrides, BuildOptions: opt.BuildOptions})
		if err != nil {
			return nil, err
		}
		path, tiles = result.TilesetPath, result.Tiles
	case BuildTypeRoadMarking, BuildTypeRoadMarkSurface:
		result, err := buildRoadMarkingGeohashSlices(ctx, input, opt)
		if err != nil {
			return nil, err
		}
		path, tiles = result.TilesetPath, result.Tiles
	case BuildTypeRoadSideWall:
		features, err := BarrierWaveFeaturesFromGeoJSON(input.Features, opt)
		if err != nil {
			return nil, err
		}
		options := BarrierWaveGeohashOptions{OutputDir: opt.OutputDir, Precision: opt.Precision, Geohashes: opt.Geohashes, ModelsOnly: opt.ModelsOnly, IntersectBound: opt.IntersectBound, Posts: opt.Posts, Chains: opt.Chains}
		if opt.Bound != "" {
			bound, err := ParseRoadSurfaceBound(opt.Bound)
			if err != nil {
				return nil, err
			}
			options.Bound = &bound
		}
		result, err := BuildBarrierWaveGeohashSlices(features, options)
		if err != nil {
			return nil, err
		}
		path, tiles, instances = result.TilesetPath, result.Tiles, result.SourceInstances
	default:
		return nil, fmt.Errorf("unsupported generated road type %q", opt.BuildType)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if opt.ModelsOnly {
		return &RoadModelResult{Tiles: tiles, SourceInstances: instances}, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var generated tilesetJSON
	if err = json.Unmarshal(data, &generated); err != nil {
		return nil, err
	}
	box := generated.Root.BoundingVolume.Box
	m := generated.Root.Transform
	if len(box) != 12 || len(m) != 16 {
		return nil, fmt.Errorf("generated road tileset requires a box and a root transform")
	}
	var world [12]float64
	for part := 0; part < 4; part++ {
		for axis := 0; axis < 3; axis++ {
			world[part*3+axis] = m[axis]*box[part*3] + m[4+axis]*box[part*3+1] + m[8+axis]*box[part*3+2]
			if part == 0 {
				world[axis] += m[12+axis]
			}
			if math.IsNaN(world[part*3+axis]) || math.IsInf(world[part*3+axis], 0) {
				return nil, fmt.Errorf("invalid generated road bounds")
			}
		}
	}
	return &RoadModelResult{TilesetPath: path, Tiles: tiles, WorldBox: world, GeometricError: generated.Root.GeometricError, SourceInstances: instances}, nil
}

// Convert wave lines outside test code while preserving complete property rows.
// A subtype mapping deliberately skips unmatched source categories, e.g. other walls.
func BarrierWaveFeaturesFromGeoJSON(fc *geojson.FeatureCollection, opt RoadModelOptions) ([]LineFeature, error) {
	if err := ValidateRoadMaterials(BuildTypeRoadSideWall, opt.Materials, opt.MaterialOverrides); err != nil {
		return nil, err
	}
	if _, err := BarrierSweepPadding(opt); err != nil {
		return nil, err
	}
	materialSets := map[string]MaterialSet{}
	if err := validateRoadModelGeometry(fc, false); err != nil {
		return nil, err
	}
	features := []LineFeature{}
	for i, f := range fc.Features {
		fields := featureFieldsFromGeoJSON(f.Properties)
		kind := opt.WaveSubtype
		if opt.WaveSubtypeField != "" {
			raw := fmt.Sprint(fields[opt.WaveSubtypeField])
			if len(opt.WaveSubtypeMapping) > 0 {
				mapped, ok := opt.WaveSubtypeMapping[raw]
				if !ok {
					continue
				}
				kind = mapped
			} else {
				kind = raw
			}
		} else if kind == "" {
			if value, ok := fields["feature_type"]; ok {
				kind = fmt.Sprint(value)
			}
		}
		if kind == "" {
			kind = "wave_two"
		}
		fields["feature_type"] = kind
		row := featureFieldsFromGeoJSON(fields)
		row["type"] = "barrier_" + kind
		featureInput := FeatureInput{BuildType: BuildTypeRoadSideWall, Geom: f.Geometry, Fields: fields, Features: []FeatureFields{row}}
		switch kind {
		case "new_jersey", "new_jersey_with_rail", "new_jersey_without_rail":
			path := strings.TrimSpace(opt.NewJerseyTemplates[kind])
			if path == "" {
				return nil, fmt.Errorf("wave feature %d requires newJerseyTemplates.%s", i, kind)
			}
			features = append(features, LineFeature{FeatureInput: featureInput, BarrierTemplatePath: path})
			continue
		case "anti_glare_board":
			tmpl, ok := opt.AntiGlareTemplates[kind]
			if !ok || strings.TrimSpace(tmpl.ModelPath) == "" {
				return nil, fmt.Errorf("road sidewall feature %d requires antiGlareTemplates.%s.modelPath", i, kind)
			}
			if err := validateAntiGlareTemplateOptions(kind, tmpl); err != nil {
				return nil, err
			}
			fields["model_path"] = strings.TrimSpace(tmpl.ModelPath)
			if tmpl.Spacing > 0 && !hasPositiveNumericField(fields, "spacing") && !hasPositiveNumericField(fields, "interval") {
				fields["spacing"] = tmpl.Spacing
			}
			if tmpl.StartOffset != 0 {
				if _, exists := fields["startoffset"]; !exists {
					fields["startoffset"] = tmpl.StartOffset
				}
			}
			if tmpl.YawDeg != 0 {
				if _, exists := fields["yaw_offset"]; !exists {
					if _, existsDeg := fields["yaw_deg"]; !existsDeg {
						fields["yaw_deg"] = tmpl.YawDeg
					}
				}
			}
			features = append(features, LineFeature{FeatureInput: featureInput})
			continue
		case "wave_two", "wave_three", "wave_nose_end", "road_curb", "concrete_wall":
		default:
			return nil, fmt.Errorf("wave feature %d has unsupported subtype %q", i, kind)
		}
		if kind == "wave_two" || kind == "wave_three" {
			boardPath := strings.TrimSpace(opt.WaveBoardTemplates[kind])
			postPath := strings.TrimSpace(opt.WavePostTemplates[kind])
			if boardPath != "" || postPath != "" {
				if boardPath == "" {
					return nil, fmt.Errorf("wave feature %d requires waveBoardTemplates.%s when wavePostTemplates.%s is set", i, kind, kind)
				}
				if postPath == "" {
					return nil, fmt.Errorf("wave feature %d requires wavePostTemplates.%s when waveBoardTemplates.%s is set", i, kind, kind)
				}
				features = append(features, LineFeature{FeatureInput: featureInput, WaveBoardTemplatePath: boardPath, WavePostTemplatePath: postPath})
				continue
			}
		}
		material, ok := materialSets[kind]
		if !ok {
			var err error
			material, err = ResolveRoadMaterials(BuildTypeRoadSideWall, kind, opt.TexturePath, opt.Materials, opt.MaterialOverrides)
			if err != nil {
				return nil, err
			}
			materialSets[kind] = material
		}
		line := LineFeature{FeatureInput: featureInput, Material: material, UV: UVOptions{Mapping: UVMappingSweep, RepeatX: 1, RepeatY: 1}}
		if kind == "road_curb" || kind == "concrete_wall" {
			profile, err := barrierSweepProfile(kind, opt.BarrierSweeps)
			if err != nil {
				return nil, err
			}
			line.Width, line.Height = profile.Width, profile.Height
		}
		features = append(features, line)
	}
	if len(features) == 0 {
		return nil, fmt.Errorf("no supported wave barrier features")
	}
	return features, nil
}

// Reject wrong geometry categories before any generated files are written.
func validateRoadModelGeometry(fc *geojson.FeatureCollection, surface bool) error {
	if fc == nil {
		return fmt.Errorf("nil road feature collection")
	}
	for i, f := range fc.Features {
		if f == nil || f.Geometry == nil {
			return fmt.Errorf("road feature %d has no geometry", i)
		}
		valid := false
		if surface {
			switch f.Geometry.(type) {
			case *geom.Polygon, *geom.MultiPolygon:
				valid = true
			}
		} else {
			switch f.Geometry.(type) {
			case *geom.LineString, *geom.MultiLineString:
				valid = true
			}
		}
		if !valid {
			return fmt.Errorf("road feature %d has unsupported geometry %T", i, f.Geometry)
		}
	}
	return nil
}

// ValidateAntiGlareTemplates checks configured anti-glare board templates before export starts.
func ValidateAntiGlareTemplates(opt RoadModelOptions) error {
	for kind, tmpl := range opt.AntiGlareTemplates {
		if strings.TrimSpace(tmpl.ModelPath) == "" {
			return fmt.Errorf("antiGlareTemplates.%s requires modelPath", kind)
		}
		if err := validateAntiGlareTemplateOptions(kind, tmpl); err != nil {
			return err
		}
	}
	return nil
}

func validateAntiGlareTemplateOptions(kind string, tmpl AntiGlareTemplateOptions) error {
	if tmpl.Spacing < 0 || math.IsNaN(float64(tmpl.Spacing)) || math.IsInf(float64(tmpl.Spacing), 0) {
		return fmt.Errorf("antiGlareTemplates.%s.spacing must be finite and non-negative", kind)
	}
	if math.IsNaN(float64(tmpl.StartOffset)) || math.IsInf(float64(tmpl.StartOffset), 0) {
		return fmt.Errorf("antiGlareTemplates.%s.startOffset must be finite", kind)
	}
	if math.IsNaN(float64(tmpl.YawDeg)) || math.IsInf(float64(tmpl.YawDeg), 0) {
		return fmt.Errorf("antiGlareTemplates.%s.yawDeg must be finite", kind)
	}
	return nil
}

func hasPositiveNumericField(fields FeatureFields, key string) bool {
	v, ok := fields[key]
	if !ok || v == nil {
		return false
	}
	switch n := v.(type) {
	case float64:
		return n > 0
	case float32:
		return n > 0
	case int:
		return n > 0
	case int64:
		return n > 0
	case json.Number:
		f, err := n.Float64()
		return err == nil && f > 0
	default:
		return false
	}
}
