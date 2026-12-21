package common

import (
	"fmt"
	"math"

	"github.com/qmuntal/gltf"
	"github.com/qmuntal/gltf/modeler"
)

const guardrailTemplateLengthKey = "guardrailTemplateLength"

type GuardrailTemplateDimensions struct {
	Length     float64
	MinZ, MaxZ float64
}

// BuildGuardrailTemplate places a static, ground-level GLB along complete line segments.
func (b *SurfaceBuilder) BuildGuardrailTemplate(feature LineFeature, lines []LocalLine) error {
	mesh, err := b.ensureInstancedModelMesh(feature.BarrierTemplatePath)
	if err != nil {
		return err
	}
	dimensions, err := b.templateDimensions(mesh)
	if err != nil {
		return fmt.Errorf("template %s: %w", feature.BarrierTemplatePath, err)
	}
	var transforms []instancedTransform
	for _, line := range lines {
		transforms = append(transforms, GuardrailTemplateLine(line, dimensions, curbDirection(feature.Fields) == 2)...)
	}
	if len(transforms) == 0 {
		return fmt.Errorf("template %s has no nonzero horizontal segments to place on", feature.BarrierTemplatePath)
	}
	var featureID uint32
	if b.metadata != nil {
		featureID = b.metadata.RegisterFeatureRows(feature.Features, feature.Fields)[0]
	}
	b.addGuardrailTemplateNode(mesh, "barrier_"+featureFieldString(feature.Fields, "feature_type"), transforms, featureID, dimensions.Length)
	return nil
}

func (b *SurfaceBuilder) templateDimensions(mesh int) (GuardrailTemplateDimensions, error) {
	if dimensions, ok := b.guardrailTemplateDimensions[mesh]; ok {
		return dimensions, nil
	}
	dimensions, err := guardrailTemplateMeshDimensions(b.doc, mesh)
	if err != nil {
		return GuardrailTemplateDimensions{}, err
	}
	if b.guardrailTemplateDimensions == nil {
		b.guardrailTemplateDimensions = make(map[int]GuardrailTemplateDimensions)
	}
	b.guardrailTemplateDimensions[mesh] = dimensions
	return dimensions, nil
}

func (b *SurfaceBuilder) addGuardrailTemplateNode(mesh int, name string, transforms []instancedTransform, featureID uint32, length float64) {
	addInstancedMeshNode(b.doc, mesh, name, transforms, featureID)
	b.doc.Nodes[len(b.doc.Nodes)-1].Extras = map[string]any{guardrailTemplateLengthKey: length}
}

func guardrailTemplateMeshDimensions(doc *gltf.Document, mesh int) (GuardrailTemplateDimensions, error) {
	minX, minY, maxX := math.Inf(1), math.Inf(1), math.Inf(-1)
	minZ, maxZ := math.Inf(1), math.Inf(-1)
	for _, prim := range doc.Meshes[mesh].Primitives {
		positions, err := modeler.ReadPosition(doc, doc.Accessors[prim.Attributes[gltf.POSITION]], nil)
		if err != nil {
			return GuardrailTemplateDimensions{}, err
		}
		for _, p := range positions {
			for _, v := range p {
				if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
					return GuardrailTemplateDimensions{}, fmt.Errorf("non-finite template position")
				}
			}
			minX = math.Min(minX, float64(p[0]))
			minY = math.Min(minY, float64(p[1]))
			maxX = math.Max(maxX, float64(p[0]))
			minZ = math.Min(minZ, float64(p[2]))
			maxZ = math.Max(maxZ, float64(p[2]))
		}
	}
	if math.Abs(minX) > .001 || math.Abs(minY) > .001 || maxX <= .001 {
		return GuardrailTemplateDimensions{}, fmt.Errorf("expected a ground-level start at X=0 and positive length on +X")
	}
	return GuardrailTemplateDimensions{Length: maxX, MinZ: minZ, MaxZ: maxZ}, nil
}

// GuardrailTemplateLine extends the two segments bordering each outside corner.
// Only the adjacent instances change length, so the rest of the line keeps its
// original template spacing. The strip stays instanced, including at the bend.
func GuardrailTemplateLine(line LocalLine, dimensions GuardrailTemplateDimensions, reverse bool) []instancedTransform {
	points := dedupeLinePoints(line.Points)
	if len(points) < 2 {
		return nil
	}
	overlaps := make([]float64, len(points))
	for i := 1; i+1 < len(points); i++ {
		overlaps[i] = guardrailCornerOverlap(points[i-1], points[i], points[i+1], dimensions, reverse)
	}
	if line.Closed && len(points) > 3 {
		overlaps[0] = guardrailCornerOverlap(points[len(points)-2], points[0], points[1], dimensions, reverse)
		overlaps[len(points)-1] = overlaps[0]
	}
	var transforms []instancedTransform
	for i := 1; i < len(points); i++ {
		start, end := points[i-1], points[i]
		startOverlap, endOverlap := overlaps[i-1], overlaps[i]
		// Match the rigid barrier's side convention for off-centre profiles.
		if reverse {
			start, end = end, start
			startOverlap, endOverlap = endOverlap, startOverlap
		}
		batch := GuardrailTemplateSegments(start, end, 0, dimensions.Length)
		if len(batch) == 0 {
			continue
		}
		extendGuardrailInstance(&batch[0], dimensions.Length, startOverlap, true)
		extendGuardrailInstance(&batch[len(batch)-1], dimensions.Length, endOverlap, false)
		transforms = append(transforms, batch...)
	}
	return transforms
}

func guardrailCornerOverlap(a, b, c [3]float32, dimensions GuardrailTemplateDimensions, reverse bool) float64 {
	inX, inZ := float64(b[0])-float64(a[0]), float64(b[2])-float64(a[2])
	outX, outZ := float64(c[0])-float64(b[0]), float64(c[2])-float64(b[2])
	inLen, outLen := math.Hypot(inX, inZ), math.Hypot(outX, outZ)
	if inLen <= 1e-6 || outLen <= 1e-6 {
		return 0
	}
	cross := (inX*outZ - inZ*outX) / (inLen * outLen)
	if math.Abs(cross) <= 1e-6 {
		return 0
	}
	dot := (inX*outX + inZ*outZ) / (inLen * outLen)
	outside := dimensions.MaxZ
	if (cross > 0) != reverse {
		outside = -dimensions.MinZ
	}
	if outside <= 0 {
		return 0
	}
	// The offset edges meet at d*tan(turn/2). Bound the overlap at sharp
	// turns and around short digitized segments to avoid long protrusions.
	ideal := outside * math.Tan(math.Atan2(math.Abs(cross), dot)/2)
	return math.Min(ideal, math.Min(outside, .5*math.Min(inLen, outLen)))
}

func extendGuardrailInstance(tr *instancedTransform, templateLength, horizontalOverlap float64, before bool) {
	if horizontalOverlap == 0 {
		return
	}
	forward := rotateVec3(tr.Rotation, [3]float32{1, 0, 0})
	horizontal := math.Hypot(float64(forward[0]), float64(forward[2]))
	if horizontal <= 1e-6 {
		return
	}
	extension := float32(horizontalOverlap / horizontal)
	tr.Scale[0] += extension / float32(templateLength)
	if before {
		for axis := range tr.Translation {
			tr.Translation[axis] -= extension * forward[axis]
		}
	}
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
