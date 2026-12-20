package road

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"cesium-tileset-tool/cesium"
	"cesium-tileset-tool/map3d/road/common"
	"cesium-tileset-tool/mapmodel/aabb"
	"github.com/mmcloughlin/geohash"
	"github.com/qmuntal/gltf"
	"github.com/qmuntal/gltf/modeler"
)

const guardrailTemplateLength = 4.0

type templateRailInstance struct {
	translation [3]float32
	rotation    [4]float32
	scale       [3]float32
	feature     int
}

// TestBarrierTemplateGeohashSlices exports boards and posts from static GLB templates. Supply
// MAP3D_TEST_BARRIER_TEMPLATE_FILE to use one mixed WGS84 GeoJSON file.
func TestBarrierTemplateGeohashSlices(t *testing.T) {
	specs := []struct {
		source, board, post string
		baseHeight          float32
	}{
		{"road_bxhl.geojson", "two_waves_guardrail_4m.glb", "two_waves_guardrail_post.glb", .445},
		{"road_bxhl_sbb.geojson", "three_waves_guardrail_4m.glb", "three_waves_guardrail_post.glb", .444},
	}
	precision := 6
	if raw := os.Getenv("MAP3D_TEST_GEOHASH_PRECISION"); raw != "" {
		var err error
		precision, err = strconv.Atoi(raw)
		if err != nil || precision < 4 || precision > 7 {
			t.Fatalf("invalid Geohash precision %q: want 4–7", raw)
		}
	}
	var bound *[4]float64
	if raw := os.Getenv("MAP3D_TEST_BOUND"); raw != "" {
		parsed, err := ParseRoadSurfaceBound(raw)
		if err != nil {
			t.Fatal(err)
		}
		bound = &parsed
	}

	mixed := os.Getenv("MAP3D_TEST_BARRIER_TEMPLATE_FILE")
	inputs := []string{mixed}
	if mixed == "" {
		inputs = []string{filepath.Join("test", specs[0].source), filepath.Join("test", specs[1].source)}
	}
	var features []LineFeature
	for _, input := range inputs {
		for _, f := range readFeatureCollectionForTest(t, input).Features {
			if f == nil || f.Geometry == nil {
				continue
			}
			class := fmt.Sprint(f.Properties["bxdl"])
			if class != "7" && class != "22" {
				continue
			}
			if bound != nil && !roadSliceGeometryInsideBound(f.Geometry, *bound) {
				continue
			}
			features = append(features, LineFeature{FeatureInput: FeatureInput{
				BuildType: BuildTypeBarrierWave, Geom: f.Geometry, Fields: featureFieldsFromGeoJSON(f.Properties),
			}})
		}
	}
	if len(features) == 0 {
		t.Fatal("no bxdl=7 or bxdl=22 lines in the selected data")
	}
	ctx, err := ResolveTileContextAuto(TileContext{TileID: "barrier-template", SRID: 4326, UseENU: true}, nil, features, nil)
	if err != nil {
		t.Fatal(err)
	}
	coordinates, err := common.NewCoordinatePipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := aabb.NewENUFrame(ctx.BasePoint[0], ctx.BasePoint[1], ctx.BasePoint[2])
	if err != nil {
		t.Fatal(err)
	}
	hashes := roadSliceGeohashes(ctx.Region, precision)
	cells := make([]waveSliceCell, len(hashes))
	for i, hash := range hashes {
		cells[i] = waveSliceCell{hash: hash, boundary: roadSliceProjectedBoundary(frame, geohash.BoundingBox(hash), ctx.BasePoint[2])}
	}

	models := [4]string{specs[0].board, specs[1].board, specs[0].post, specs[1].post}
	batches := make([][4][]templateRailInstance, len(cells))
	var placed, written [4]int
	add := func(modelIndex, featureIndex int, instance templateRailInstance) {
		instance.feature = featureIndex
		owner := waveCellOwner(templateRailAnchor(instance, modelIndex >= len(specs)), cells)
		if owner < 0 {
			t.Fatalf("feature %d: %s anchor outside Geohash cells", featureIndex, models[modelIndex])
		}
		batches[owner][modelIndex] = append(batches[owner][modelIndex], instance)
		placed[modelIndex]++
	}
	var boardRearZ [2]float32
	for i, spec := range specs {
		board, err := gltf.Open(filepath.Join("test", "models", spec.board))
		if err != nil {
			t.Fatal(err)
		}
		minv, _, err := waveRenderedBounds(board)
		if err != nil {
			t.Fatalf("%s: read board bounds: %v", spec.board, err)
		}
		// The actual rear edge already includes the corrugation and sheet thickness.
		boardRearZ[i] = float32(minv[2])
	}
	for featureIndex, feature := range features {
		modelIndex := 0
		if fmt.Sprint(feature.Fields["bxdl"]) == "22" {
			modelIndex = 1
		}
		lines, err := coordinates.ToLocalLine(feature)
		if err != nil {
			t.Fatalf("feature %d: %v", featureIndex, err)
		}
		for _, line := range lines {
			base := specs[modelIndex].baseHeight
			panels := templateRailLinePanels(line.Points, base)
			for _, panel := range panels {
				add(modelIndex, featureIndex, panel)
			}
			for i := 1; i < len(panels); i++ {
				if post, ok := templateRailJointPost(panels[i-1], panels[i], base, boardRearZ[modelIndex]); ok {
					add(modelIndex+len(specs), featureIndex, post)
				}
			}
			if line.Closed && len(panels) > 1 {
				if post, ok := templateRailJointPost(panels[len(panels)-1], panels[0], base, boardRearZ[modelIndex]); ok {
					add(modelIndex+len(specs), featureIndex, post)
				}
			}
		}
	}

	out := os.Getenv("MAP3D_TEST_OUTPUT_DIR")
	if out == "" {
		out = t.TempDir()
	}
	out = filepath.Join(out, "barrier-template-geohash")
	root := tilesetJSON{Asset: tilesetAsset{Version: "1.1"}, GeometricError: 100,
		Root: tilesetRoot{GeometricError: 100, Refine: "ADD"}}
	transform := cesium.GenerateTransformMatrixUP(ctx.BasePoint[0], ctx.BasePoint[1], ctx.BasePoint[2], 0)
	root.Root.Transform = transform[:]
	var minAll, maxAll [3]float64
	for i := range minAll {
		minAll[i], maxAll[i] = math.Inf(1), math.Inf(-1)
	}
	nonemptyCells := 0
	for i, cell := range cells {
		hasContent := false
		for modelIndex, instances := range batches[i] {
			if len(instances) == 0 {
				continue
			}
			hasContent = true
			model := models[modelIndex]
			isPost := modelIndex >= len(specs)
			doc := buildTemplateRailDocumentForTest(t, filepath.Join("test", "models", model), instances, features)
			relative := "tiles/" + cell.hash + "/" + model
			filename := filepath.Join(out, filepath.FromSlash(relative))
			if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
				t.Fatal(err)
			}
			data, err := waveEncode(doc)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filename, data, 0644); err != nil {
				t.Fatal(err)
			}
			readback, err := gltf.Open(filename)
			if err != nil {
				t.Fatal(err)
			}
			if err := waveNormalizeExtensions(readback); err != nil {
				t.Fatal(err)
			}
			if err := ValidateStructuralMetadataBufferViews(readback); err != nil {
				t.Fatal(err)
			}
			tr, rot, scales, ids, ok, err := readInstancedNodeAttributes(readback, readback.Nodes[0])
			if err != nil || !ok || len(tr) != len(instances) {
				t.Fatalf("%s: expected %d instances, got %d (%v)", relative, len(instances), len(tr), err)
			}
			for j, instance := range instances {
				if tr[j] != instance.translation || rot[j] != instance.rotation || scales[j] != instance.scale ||
					ids[j] >= uint32(len(instances)) || waveCellOwner(templateRailAnchor(instance, isPost), cells) != i {
					t.Fatalf("%s: invalid instance %d", relative, j)
				}
			}
			written[modelIndex] += len(tr)
			minv, maxv, err := waveRenderedBounds(readback)
			if err != nil {
				t.Fatal(err)
			}
			root.Root.Children = append(root.Root.Children, tilesetRoot{
				BoundingVolume: tilesetBoundingVolume{Box: buildTilesetBox(minv, maxv, TilesetBuildOptions{})},
				Content:        &tilesetContent{URI: relative},
			})
			for axis := range minAll {
				minAll[axis] = math.Min(minAll[axis], minv[axis])
				maxAll[axis] = math.Max(maxAll[axis], maxv[axis])
			}
		}
		if hasContent {
			nonemptyCells++
		}
	}
	if nonemptyCells == 0 || written != placed {
		t.Fatalf("Geohash cells=%d, planned=%v, written=%v", nonemptyCells, placed, written)
	}
	if mixed == "" && bound == nil && (nonemptyCells < 2 || written[0] == 0 || written[1] == 0 || written[2] == 0 || written[3] == 0) {
		t.Fatalf("bundled data should produce both types across multiple cells: %d, %v", nonemptyCells, written)
	}
	root.Root.BoundingVolume.Box = buildTilesetBox(minAll, maxAll, TilesetBuildOptions{})
	data, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(out, "tileset.json")
	if err := os.WriteFile(filename, data, 0644); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %d Geohash cells, %d GLBs, bxdl=7: %d panels / %d posts, bxdl=22: %d panels / %d posts",
		filename, nonemptyCells, len(root.Root.Children), written[0], written[2], written[1], written[3])
}

func TestBarrierTemplateStraightSegments(t *testing.T) {
	start, end := [3]float32{10, 20, 30}, [3]float32{13, 24, 42}
	const base = float32(.445)
	panels := templateRailStraightSegment(start, end, base)
	if len(panels) != 4 {
		t.Fatalf("13 m line: got %d panels, want 4", len(panels))
	}
	for i, panel := range panels {
		wantScale := float32(1)
		if i == len(panels)-1 {
			wantScale = .25
		}
		if panel.scale != ([3]float32{wantScale, 1, 1}) {
			t.Fatalf("panel %d: unexpected scale %v", i, panel.scale)
		}
		next := end
		next[1] += base
		if i+1 < len(panels) {
			next = panels[i+1].translation
		}
		midpoint := templateRailMidpoint(panel)
		for axis := range next {
			got := midpoint[axis]*2 - panel.translation[axis]
			if math.Abs(float64(got-next[axis])) > 1e-5 {
				t.Fatalf("panel %d axis %d: endpoint %f does not meet %f", i, axis, got, next[axis])
			}
		}
	}
}

func TestBarrierTemplateJointPosts(t *testing.T) {
	const base = float32(.445)
	points := [][3]float32{{0, 0, 0}, {5, 1, 0}, {5, 1, 2}}
	panels := templateRailLinePanels(points, base)
	if len(panels) != 3 {
		t.Fatalf("sloped line with a turn: got %d panels, want 3", len(panels))
	}
	straightStation := float32(4 / math.Hypot(5, 1))
	// Check both the current rear-origin GLBs and a board whose sheet crosses Z=0.
	for _, rearZ := range []float32{0, -.0015} {
		expected := [][3]float32{
			{5 * straightStation, straightStation, rearZ},
			{5 - rearZ, 1, 0},
		}
		expectedRear := [][2]float64{{0, -1}, {1, 0}}
		for i, want := range expected {
			post, ok := templateRailJointPost(panels[i], panels[i+1], base, rearZ)
			if !ok || post.rotation[0] != 0 || post.rotation[2] != 0 || post.scale != ([3]float32{1, 1, 1}) {
				t.Fatalf("joint %d: expected one upright post, got %+v", i, post)
			}
			for axis := range want {
				if math.Abs(float64(post.translation[axis]-want[axis])) > 1e-6 {
					t.Fatalf("joint %d: post at %v, want %v", i, post.translation, want)
				}
			}
			x, z := templateRailBackNormal(post)
			if math.Abs(x-expectedRear[i][0]) > 1e-6 || math.Abs(z-expectedRear[i][1]) > 1e-6 {
				t.Fatalf("joint %d: post rear points to [%f %f], want %v", i, x, z, expectedRear[i])
			}
		}
	}
	disconnected := panels[2]
	disconnected.translation[1]++
	if _, ok := templateRailJointPost(panels[1], disconnected, base, 0); ok {
		t.Fatal("generated a post across a break in the line")
	}
}

func templateRailLinePanels(points [][3]float32, baseHeight float32) []templateRailInstance {
	var panels []templateRailInstance
	for i := 1; i < len(points); i++ {
		panels = append(panels, templateRailStraightSegment(points[i-1], points[i], baseHeight)...)
	}
	return panels
}

// A joint owns one upright post even when its two panels are in different tiles.
func templateRailJointPost(previous, next templateRailInstance, baseHeight, rearZ float32) (templateRailInstance, bool) {
	end := templateRailPoint(previous, 1)
	joint := next.translation
	// Allow float32 endpoint rounding in the shared local frame, but never
	// create a post across a break (for example, after a skipped vertical segment).
	for axis := range end {
		if math.Abs(float64(end[axis]-joint[axis])) > .02 {
			return templateRailInstance{}, false
		}
	}

	// At a turn, use the next panel's contact plane and yaw. Blender +Y
	// exports as glTF -Z (away from the board) with the +Y Up option.
	bx, bz := templateRailBackNormal(next)
	joint[0] -= float32(bx) * rearZ
	joint[2] -= float32(bz) * rearZ
	joint[1] -= baseHeight
	sin, cos := math.Sincos(math.Atan2(-bx, -bz) / 2)
	return templateRailInstance{
		translation: joint,
		rotation:    [4]float32{0, float32(sin), 0, float32(cos)},
		scale:       [3]float32{1, 1, 1},
	}, true
}

func templateRailBackNormal(panel templateRailInstance) (float64, float64) {
	x, y, z, w := float64(panel.rotation[0]), float64(panel.rotation[1]), float64(panel.rotation[2]), float64(panel.rotation[3])
	dx, dz := 1-2*(y*y+z*z), 2*(x*z-w*y)
	horizontal := math.Hypot(dx, dz)
	return dz / horizontal, -dx / horizontal
}

func templateRailStraightSegment(start, end [3]float32, baseHeight float32) []templateRailInstance {
	return templateRailSegmentInstances(start, end, baseHeight, guardrailTemplateLength)
}

func templateRailSegmentInstances(start, end [3]float32, baseHeight float32, templateLength float64) []templateRailInstance {
	dx := float64(end[0]) - float64(start[0])
	dy := float64(end[1]) - float64(start[1])
	dz := float64(end[2]) - float64(start[2])
	horizontal := math.Hypot(dx, dz)
	length := math.Hypot(horizontal, dy)
	if horizontal <= 1e-6 {
		return nil
	}
	// Pitch follows the slope and yaw aligns the template's +X with the line.
	sy, cy := math.Sincos(-math.Atan2(dz, dx) / 2)
	sp, cp := math.Sincos(math.Atan2(dy, horizontal) / 2)
	rotation := [4]float32{float32(sy * sp), float32(sy * cp), float32(cy * sp), float32(cy * cp)}
	var instances []templateRailInstance
	for offset := 0.; offset < length-1e-6; offset += templateLength {
		part := math.Min(templateLength, length-offset)
		fraction := offset / length
		instances = append(instances, templateRailInstance{
			translation: [3]float32{start[0] + float32(dx*fraction), start[1] + float32(dy*fraction) + baseHeight, start[2] + float32(dz*fraction)},
			rotation:    rotation, scale: [3]float32{float32(part / templateLength), 1, 1},
		})
	}
	return instances
}

func templateRailAnchor(instance templateRailInstance, post bool) [3]float32 {
	if post {
		return instance.translation
	}
	return templateRailMidpoint(instance)
}

func templateRailMidpoint(instance templateRailInstance) [3]float32 {
	return templateRailPoint(instance, .5)
}

func templateRailPoint(instance templateRailInstance, fraction float32) [3]float32 {
	p := instance.translation
	x, y, z, w := instance.rotation[0], instance.rotation[1], instance.rotation[2], instance.rotation[3]
	distance := float32(guardrailTemplateLength) * fraction * instance.scale[0]
	p[0] += distance * (1 - 2*(y*y+z*z))
	p[1] += distance * 2 * (x*y + w*z)
	p[2] += distance * 2 * (x*z - w*y)
	return p
}

func buildTemplateRailDocumentForTest(t *testing.T, filename string, instances []templateRailInstance, features []LineFeature) *gltf.Document {
	t.Helper()
	doc, err := gltf.Open(filename)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Nodes) != 1 || doc.Nodes[0].Mesh == nil || len(doc.Meshes) != 1 || len(doc.Scenes) != 1 ||
		len(doc.Scenes[0].Nodes) != 1 || doc.Scenes[0].Nodes[0] != 0 {
		t.Fatalf("%s: expected a static, single-mesh template", filename)
	}
	node := doc.Nodes[0]
	const gpu = "EXT_mesh_gpu_instancing"
	const featureExtension = "EXT_instance_features"
	if node.Extensions == nil {
		node.Extensions = gltf.Extensions{}
	}
	metadata := common.NewFeatureMetadataBuilder(doc)
	idsByFeature := map[int]uint32{}
	var featureCount uint32
	translations := make([][3]float32, len(instances))
	rotations := make([][4]float32, len(instances))
	scales := make([][3]float32, len(instances))
	ids := make([]uint32, len(instances))
	for i, instance := range instances {
		id, ok := idsByFeature[instance.feature]
		if !ok {
			fields := features[instance.feature].Fields
			id = metadata.RegisterFeatureRows(nil, FeatureFields{"id": fmt.Sprint(fields["id"]), "bxdl": fmt.Sprint(fields["bxdl"])})[0]
			idsByFeature[instance.feature] = id
			featureCount = max(featureCount, id+1)
		}
		ids[i] = id
		translations[i], rotations[i], scales[i] = instance.translation, instance.rotation, instance.scale
	}
	if err := metadata.Finalize(); err != nil {
		t.Fatal(err)
	}
	node.Extensions[gpu] = map[string]any{"attributes": map[string]any{
		"TRANSLATION":   modeler.WriteAccessor(doc, gltf.TargetArrayBuffer, translations),
		"ROTATION":      modeler.WriteAccessor(doc, gltf.TargetArrayBuffer, rotations),
		"SCALE":         modeler.WriteAccessor(doc, gltf.TargetArrayBuffer, scales),
		"_FEATURE_ID_0": modeler.WriteAccessor(doc, gltf.TargetArrayBuffer, ids),
	}}
	node.Extensions[featureExtension] = map[string]any{"featureIds": []map[string]any{{
		"attribute": 0, "propertyTable": 0, "featureCount": featureCount,
	}}}
	doc.ExtensionsUsed = append(doc.ExtensionsUsed, gpu, featureExtension)
	doc.ExtensionsRequired = append(doc.ExtensionsRequired, gpu)
	return doc
}
