package common

import (
	"fmt"
	"math"
	"slices"
	"strings"
)

// BuildGuardrailWaveTemplates loads the configured board GLB and samples both
// boards and upright posts from the same ChainSampling + posts.Spacing stations
// so every post sits strictly at a board joint without extra vertex posts.
func (b *SurfaceBuilder) BuildGuardrailWaveTemplates(feature LineFeature, lines []LocalLine) error {
	kind := featureFieldString(feature.Fields, "feature_type")
	var baseHeight, defaultPanel float32
	switch kind {
	case "wave_two":
		baseHeight, defaultPanel = defaultGuardrailRailHeight, defaultGuardrailRailHeightAll
	case "wave_three":
		baseHeight, defaultPanel = defaultGuardrailThreeWaveRailHeight, defaultGuardrailThreeWaveRailHeightAll
	default:
		return fmt.Errorf("unsupported wave post subtype %q", kind)
	}
	boardPath := strings.TrimSpace(feature.WaveBoardTemplatePath)
	if boardPath == "" {
		return fmt.Errorf("%s board template path is empty", kind)
	}
	postPath := strings.TrimSpace(feature.WavePostTemplatePath)
	if postPath == "" {
		return fmt.Errorf("%s post template path is empty", kind)
	}

	boardMesh, err := b.ensureInstancedModelMesh(boardPath)
	if err != nil {
		return fmt.Errorf("%s board template: %w", kind, err)
	}
	dimensions, err := b.templateDimensions(boardMesh)
	if err != nil {
		return fmt.Errorf("wave board %s: %w", boardPath, err)
	}
	postMesh, err := b.ensureInstancedModelMesh(postPath)
	if err != nil {
		return fmt.Errorf("%s post template: %w", kind, err)
	}
	railHeight, railHeightAll := guardrailRailHeights(feature.Fields, baseHeight, defaultPanel)
	postOpts, err := resolveGuardrailPosts(feature.GuardrailPosts, railHeight, railHeightAll)
	if err != nil {
		return err
	}

	reverseBoard := guardrailDirection(feature.Fields) == 1
	var boards, posts []instancedTransform
	for lineIndex, line := range lines {
		var sampling *LineChainSampling
		if len(feature.ChainSampling) > 0 {
			if len(feature.ChainSampling) != len(lines) {
				return fmt.Errorf("guardrail chain part count changed")
			}
			sampling = &feature.ChainSampling[lineIndex]
		}
		panels, linePosts, err := buildGuardrailWaveTemplateLine(line, sampling, float64(postOpts.Spacing), baseHeight, dimensions.Length, float32(dimensions.MinZ), reverseBoard)
		if err != nil {
			return err
		}
		boards = append(boards, panels...)
		posts = append(posts, linePosts...)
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

// buildGuardrailWaveTemplateLine derives both board spans and post positions from
// one shared set of cumulative chain stations along line.
func buildGuardrailWaveTemplateLine(line LocalLine, sampling *LineChainSampling, spacing float64, baseHeight float32, templateLength float64, rearZ float32, reverseBoard bool) ([]instancedTransform, []instancedTransform, error) {
	if !chainFinite(spacing) || spacing <= 0 {
		return nil, nil, fmt.Errorf("invalid post spacing")
	}
	points := dedupeLinePoints(line.Points)
	if len(points) < 2 {
		return nil, nil, nil
	}
	cum := polylineCumLengthsF32(points)
	length := float64(cum[len(cum)-1])
	if length <= 1e-6 {
		return nil, nil, nil
	}

	const eps = 1e-6
	var postLineDists []float64
	if sampling != nil {
		if !chainFinite(sampling.StartOffset) || !chainFinite(sampling.Length) || sampling.StartOffset < 0 || sampling.Length <= 0 {
			return nil, nil, fmt.Errorf("invalid chain stationing")
		}
		if math.Abs(length-sampling.Length) > 1e-5 {
			return nil, nil, fmt.Errorf("chain geometry changed after preprocessing; prepare before slicing, never reuse on cut fragments")
		}
		first := math.Ceil((sampling.StartOffset-eps)/spacing)*spacing - sampling.StartOffset
		if first < 0 {
			first = 0
		}
		for k := 0; ; k++ {
			d := first + float64(k)*spacing
			if d >= length-eps {
				break
			}
			if sampling.Reverse {
				postLineDists = append(postLineDists, length-d)
			} else {
				postLineDists = append(postLineDists, d)
			}
		}
		if sampling.IncludeEnd {
			if sampling.Reverse {
				postLineDists = append(postLineDists, 0)
			} else {
				postLineDists = append(postLineDists, length)
			}
		}
	} else {
		for d := 0.0; d < length-eps; d += spacing {
			postLineDists = append(postLineDists, d)
		}
		if len(postLineDists) == 0 || length-postLineDists[len(postLineDists)-1] > 0.01 {
			postLineDists = append(postLineDists, length)
		}
	}

	panelDists := make([]float64, 0, len(postLineDists)+2)
	panelDists = append(panelDists, 0)
	panelDists = append(panelDists, postLineDists...)
	panelDists = append(panelDists, length)
	slices.Sort(panelDists)
	dedupedPanels := panelDists[:0]
	for _, d := range panelDists {
		if len(dedupedPanels) == 0 || d-dedupedPanels[len(dedupedPanels)-1] > 1e-4 {
			dedupedPanels = append(dedupedPanels, d)
		}
	}

	var boards []instancedTransform
	for i := 1; i < len(dedupedPanels); i++ {
		start := samplePolylineAt(points, cum, float32(dedupedPanels[i-1])).Point
		end := samplePolylineAt(points, cum, float32(dedupedPanels[i])).Point
		if reverseBoard {
			start, end = end, start
		}
		if tr, ok := guardrailTemplateSpan(start, end, baseHeight, templateLength); ok {
			boards = append(boards, tr)
		}
	}

	posts := make([]instancedTransform, 0, len(postLineDists))
	for _, d := range postLineDists {
		sample := samplePolylineAt(points, cum, float32(d))
		support := instancedTransform{
			Translation: sample.Point,
			Rotation:    quaternionFromForward(sample.Forward),
			Scale:       [3]float32{1, 1, 1},
		}
		posts = append(posts, guardrailTemplateSupportPost(support, reverseBoard, rearZ))
	}
	return boards, posts, nil
}

// guardrailTemplateSpan places one board instance spanning exactly start -> end,
// aligned along +X and scaled along X relative to templateLength.
func guardrailTemplateSpan(start, end [3]float32, baseHeight float32, templateLength float64) (instancedTransform, bool) {
	dx := float64(end[0]) - float64(start[0])
	dy := float64(end[1]) - float64(start[1])
	dz := float64(end[2]) - float64(start[2])
	horizontal := math.Hypot(dx, dz)
	length := math.Hypot(horizontal, dy)
	if horizontal <= 1e-6 || templateLength <= 0 || math.IsNaN(length) || math.IsInf(length, 0) {
		return instancedTransform{}, false
	}
	sy, cy := math.Sincos(-math.Atan2(dz, dx) / 2)
	sp, cp := math.Sincos(math.Atan2(dy, horizontal) / 2)
	return instancedTransform{
		Translation: [3]float32{start[0], start[1] + baseHeight, start[2]},
		Rotation:    [4]float32{float32(sy * sp), float32(sy * cp), float32(cy * sp), float32(cy * cp)},
		Scale:       [3]float32{float32(length / templateLength), 1, 1},
	}, true
}

// guardrailTemplateSupportPost converts a chain-sampled support into an upright
// post template transform aligned to the board's rear face.
func guardrailTemplateSupportPost(support instancedTransform, reverseBoard bool, rearZ float32) instancedTransform {
	forward := rotateVec3(support.Rotation, [3]float32{0, 0, 1})
	dx, dz := normalize2(float64(forward[0]), float64(forward[2]))
	if reverseBoard {
		dx, dz = -dx, -dz
	}
	joint := support.Translation
	joint[0] -= float32(dz) * rearZ
	joint[2] += float32(dx) * rearZ
	sin, cos := math.Sincos(-math.Atan2(dz, dx) / 2)
	return instancedTransform{
		Translation: joint,
		Rotation:    [4]float32{0, float32(sin), 0, float32(cos)},
		Scale:       [3]float32{1, 1, 1},
	}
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
