package common

import (
	"bytes"
	"embed"
	"fmt"
	"math"
	"slices"

	"github.com/qmuntal/gltf"
)

//go:embed models/two_waves_guardrail_4m.glb models/three_waves_guardrail_4m.glb
var guardrailWaveModels embed.FS

// BuildGuardrailWaveTemplates uses the matching stock board and places the
// configured post's origin on the board's rear face at each joint.
func (b *SurfaceBuilder) BuildGuardrailWaveTemplates(feature LineFeature, lines []LocalLine) error {
	kind := featureFieldString(feature.Fields, "feature_type")
	var boardPath string
	var baseHeight float32
	switch kind {
	case "wave_two":
		boardPath, baseHeight = "models/two_waves_guardrail_4m.glb", defaultGuardrailRailHeight
	case "wave_three":
		boardPath, baseHeight = "models/three_waves_guardrail_4m.glb", defaultGuardrailThreeWaveRailHeight
	default:
		return fmt.Errorf("unsupported wave post subtype %q", kind)
	}

	boardMesh, ok := b.instancedModels["embedded:"+boardPath]
	if !ok {
		data, err := guardrailWaveModels.ReadFile(boardPath)
		if err != nil {
			return err
		}
		doc := gltf.NewDocument()
		if err := gltf.NewDecoder(bytes.NewReader(data)).Decode(doc); err != nil {
			return fmt.Errorf("load wave board %s: %w", boardPath, err)
		}
		boardMesh, err = importInstancedModelDocument(b.doc, doc, boardPath)
		if err != nil {
			return err
		}
		b.instancedModels["embedded:"+boardPath] = boardMesh
	}
	dimensions, err := b.templateDimensions(boardMesh)
	if err != nil {
		return fmt.Errorf("wave board %s: %w", boardPath, err)
	}
	postMesh, err := b.ensureInstancedModelMesh(feature.WavePostTemplatePath)
	if err != nil {
		return fmt.Errorf("%s post template: %w", kind, err)
	}

	var boards, posts []instancedTransform
	for _, line := range lines {
		points := dedupeLinePoints(line.Points)
		if guardrailDirection(feature.Fields) == 2 {
			points = slices.Clone(points)
			slices.Reverse(points)
		}
		var panels []instancedTransform
		for i := 1; i < len(points); i++ {
			panels = append(panels, GuardrailTemplateSegments(points[i-1], points[i], baseHeight, dimensions.Length)...)
		}
		for i := 1; i < len(panels); i++ {
			if post, ok := guardrailTemplateJointPost(panels[i-1], panels[i], dimensions.Length, baseHeight, float32(dimensions.MinZ)); ok {
				posts = append(posts, post)
			}
		}
		if line.Closed && len(panels) > 1 {
			if post, ok := guardrailTemplateJointPost(panels[len(panels)-1], panels[0], dimensions.Length, baseHeight, float32(dimensions.MinZ)); ok {
				posts = append(posts, post)
			}
		}
		boards = append(boards, panels...)
	}
	if len(boards) == 0 {
		return fmt.Errorf("%s has no nonzero horizontal segments to place boards on", kind)
	}
	var featureID uint32
	if b.metadata != nil {
		featureID = b.metadata.RegisterFeatureRows(feature.Features, feature.Fields)[0]
	}
	b.addGuardrailTemplateNode(boardMesh, "barrier_"+kind+"_board", boards, featureID, dimensions.Length)
	if len(posts) > 0 {
		addInstancedMeshNode(b.doc, postMesh, "barrier_"+kind+"_post", posts, featureID)
	}
	return nil
}

// guardrailTemplateJointPost puts one upright post at a shared endpoint, using
// the outgoing board's horizontal direction. A gap has no joint.
func guardrailTemplateJointPost(previous, next instancedTransform, length float64, baseHeight, rearZ float32) (instancedTransform, bool) {
	end := transformImportedPosition(modelNodeTransform(previous), [3]float32{float32(length), 0, 0})
	joint := next.Translation
	for axis := range joint {
		if math.Abs(float64(end[axis]-joint[axis])) > .02 {
			return instancedTransform{}, false
		}
	}
	forward := rotateVec3(next.Rotation, [3]float32{1, 0, 0})
	dx, dz := normalize2(float64(forward[0]), float64(forward[2]))
	joint[0] -= float32(dz) * rearZ
	joint[2] += float32(dx) * rearZ
	joint[1] -= baseHeight
	sin, cos := math.Sincos(-math.Atan2(dz, dx) / 2)
	return instancedTransform{
		Translation: joint,
		Rotation:    [4]float32{0, float32(sin), 0, float32(cos)},
		Scale:       [3]float32{1, 1, 1},
	}, true
}
