package common

import (
	"fmt"
	"math"

	"github.com/qmuntal/gltf"
	"github.com/qmuntal/gltf/modeler"
)

const guardrailTemplateLengthKey = "guardrailTemplateLength"

// BuildGuardrailTemplate places a static, ground-level GLB along complete line segments.
func (b *SurfaceBuilder) BuildGuardrailTemplate(feature LineFeature, lines []LocalLine) error {
	mesh, err := b.ensureInstancedModelMesh(feature.BarrierTemplatePath)
	if err != nil {
		return err
	}
	if b.guardrailTemplateLengths == nil {
		b.guardrailTemplateLengths = make(map[int]float64)
	}
	length, ok := b.guardrailTemplateLengths[mesh]
	if !ok {
		length, err = guardrailTemplateMeshLength(b.doc, mesh)
		if err != nil {
			return fmt.Errorf("template %s: %w", feature.BarrierTemplatePath, err)
		}
		b.guardrailTemplateLengths[mesh] = length
	}
	var transforms []instancedTransform
	for _, line := range lines {
		for i := 1; i < len(line.Points); i++ {
			start, end := line.Points[i-1], line.Points[i]
			// Match the rigid barrier's side convention for off-centre profiles.
			if curbDirection(feature.Fields) == 2 {
				start, end = end, start
			}
			transforms = append(transforms, GuardrailTemplateSegments(start, end, 0, length)...)
		}
	}
	if len(transforms) == 0 {
		return fmt.Errorf("template %s has no nonzero horizontal segments to place on", feature.BarrierTemplatePath)
	}
	var featureID uint32
	if b.metadata != nil {
		featureID = b.metadata.RegisterFeatureRows(feature.Features, feature.Fields)[0]
	}
	addInstancedMeshNode(b.doc, mesh, "barrier_"+featureFieldString(feature.Fields, "feature_type"), transforms, featureID)
	b.doc.Nodes[len(b.doc.Nodes)-1].Extras = map[string]any{guardrailTemplateLengthKey: length}
	return nil
}

func guardrailTemplateMeshLength(doc *gltf.Document, mesh int) (float64, error) {
	minX, minY, maxX := math.Inf(1), math.Inf(1), math.Inf(-1)
	for _, prim := range doc.Meshes[mesh].Primitives {
		positions, err := modeler.ReadPosition(doc, doc.Accessors[prim.Attributes[gltf.POSITION]], nil)
		if err != nil {
			return 0, err
		}
		for _, p := range positions {
			for _, v := range p {
				if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
					return 0, fmt.Errorf("non-finite template position")
				}
			}
			minX = math.Min(minX, float64(p[0]))
			minY = math.Min(minY, float64(p[1]))
			maxX = math.Max(maxX, float64(p[0]))
		}
	}
	if math.Abs(minX) > .001 || math.Abs(minY) > .001 || maxX <= .001 {
		return 0, fmt.Errorf("expected a ground-level start at X=0 and positive length on +X")
	}
	return maxX, nil
}

// GuardrailTemplateSegments aligns +X with the graded segment and scales only its
// final instance along X to fit the remaining length.
func GuardrailTemplateSegments(start, end [3]float32, baseHeight float32, templateLength float64) []instancedTransform {
	dx := float64(end[0]) - float64(start[0])
	dy := float64(end[1]) - float64(start[1])
	dz := float64(end[2]) - float64(start[2])
	horizontal := math.Hypot(dx, dz)
	length := math.Hypot(horizontal, dy)
	if horizontal <= 1e-6 || templateLength <= 0 || math.IsNaN(length) || math.IsInf(length, 0) {
		return nil
	}
	sy, cy := math.Sincos(-math.Atan2(dz, dx) / 2)
	sp, cp := math.Sincos(math.Atan2(dy, horizontal) / 2)
	rotation := [4]float32{float32(sy * sp), float32(sy * cp), float32(cy * sp), float32(cy * cp)}
	var transforms []instancedTransform
	for offset := 0.; offset < length-1e-6; offset += templateLength {
		part := math.Min(templateLength, length-offset)
		fraction := offset / length
		transforms = append(transforms, instancedTransform{
			Translation: [3]float32{start[0] + float32(dx*fraction), start[1] + float32(dy*fraction) + baseHeight, start[2] + float32(dz*fraction)},
			Rotation:    rotation, Scale: [3]float32{float32(part / templateLength), 1, 1},
		})
	}
	return transforms
}

// GuardrailInstanceAnchor uses a template segment's midpoint and leaves existing
// post instances on their original point anchor.
func GuardrailInstanceAnchor(node *gltf.Node, translation [3]float32, rotation [4]float32, scale [3]float32) [3]float32 {
	extras, _ := node.Extras.(map[string]any)
	length, ok := extras[guardrailTemplateLengthKey].(float64)
	if !ok {
		return translation
	}
	return transformImportedPosition(modelNodeTransform{Translation: translation, Rotation: rotation, Scale: scale}, [3]float32{float32(length / 2), 0, 0})
}
