package barrierwave

import (
	"cesium-tileset-tool/map3d/road/common"
	"fmt"
	"strings"

	"github.com/qmuntal/gltf"
)

type BarrierWavePlugin struct{}

func NewBarrierWavePlugin() BarrierWavePlugin {
	return BarrierWavePlugin{}
}

func (p BarrierWavePlugin) BuildType() common.BuildType {
	return common.BuildTypeRoadSideWall
}

func (p BarrierWavePlugin) BuildLine(runtime common.BuildRuntime, feature common.LineFeature) ([]*gltf.Primitive, error) {
	if feature.BuildType != p.BuildType() {
		return nil, fmt.Errorf("unexpected build type for wave barrier: %s", feature.BuildType)
	}

	clipped, err := runtime.Coordinates.ClipLineFeatureToTile(feature)
	if err != nil {
		return nil, fmt.Errorf("clip wave barrier line feature: %w", err)
	}

	primitives := make([]*gltf.Primitive, 0)
	for i := range clipped {
		lines, err := runtime.Coordinates.ToLocalLine(clipped[i])
		if err != nil {
			return nil, fmt.Errorf("convert clipped wave barrier line %d to local: %w", i, err)
		}
		if clipped[i].BarrierTemplatePath != "" {
			if err := runtime.Meshes.BuildGuardrailTemplate(clipped[i], lines); err != nil {
				return nil, err
			}
			continue
		}
		if clipped[i].WaveBoardTemplatePath != "" || clipped[i].WavePostTemplatePath != "" {
			if err := runtime.Meshes.BuildGuardrailWaveTemplates(clipped[i], lines); err != nil {
				return nil, fmt.Errorf("build wave templates from clipped line %d: %w", i, err)
			}
			continue
		}
		var prs []*gltf.Primitive
		switch barrierWaveFeatureType(clipped[i].Fields) {
		case "", "wave_two":
			prs, err = runtime.Meshes.BuildGuardrailTwoWave(clipped[i], lines)
		case "wave_three":
			prs, err = runtime.Meshes.BuildGuardrailThreeWave(clipped[i], lines)
		case "wave_nose_end":
			prs, err = runtime.Meshes.BuildGuardrailNoseEnd(clipped[i], lines)
		case "road_curb":
			prs, err = runtime.Meshes.BuildRoadCurb(clipped[i], lines)
		case "concrete_wall":
			prs, err = runtime.Meshes.BuildConcreteWall(clipped[i], lines)
		case "anti_glare_board":
			prs, err = runtime.Meshes.BuildAntiGlareBoard(clipped[i], lines)
		default:
			err = fmt.Errorf("unsupported barrier wave feature_type: %s", barrierWaveFeatureType(clipped[i].Fields))
		}
		if err != nil {
			return nil, fmt.Errorf("build wave barrier from clipped line %d: %w", i, err)
		}
		primitives = append(primitives, prs...)
	}
	return primitives, nil
}

func barrierWaveFeatureType(fields common.FeatureFields) string {
	if fields == nil {
		return ""
	}
	v, ok := fields["feature_type"]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}
