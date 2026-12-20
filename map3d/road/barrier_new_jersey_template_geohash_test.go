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
	"github.com/twpayne/go-geom"
	"github.com/twpayne/go-geom/encoding/geojson"
)

// TestNewJerseyTemplateGeohashSlices exports bxdl 6, 21 and 25 with GPU instances.
// MAP3D_TEST_NEW_JERSEY_FILE overrides the default mixed WGS84 line features.
// MAP3D_TEST_NEW_JERSEY_TEMPLATE_6, _21 and _25 override individual templates.
// Templates use metres, glTF +X along the line, +Y up and a ground-level start
// at the origin. Export one static mesh/node with identity transforms.
func TestNewJerseyTemplateGeohashSlices(t *testing.T) {
	const testName = "new-jersey-template-geohash"
	codes := [...]string{"6", "21", "25"}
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

	input := os.Getenv("MAP3D_TEST_NEW_JERSEY_FILE")
	var data []*geojson.Feature
	if input != "" {
		data = readFeatureCollectionForTest(t, input).Features
	} else {
		data = append(data, readFeatureCollectionForTest(t, filepath.Join("test", "road_xzx.geojson")).Features...)
		data = append(data, readFeatureCollectionForTest(t, filepath.Join("test", "road_snglq.geojson")).Features...)
		// The checked-in data covers 6 and 25. Include a separate graded line for 21.
		data = append(data, &geojson.Feature{
			Geometry: geom.NewLineString(geom.XYZ).MustSetCoords([]geom.Coord{
				{117.2950, 40.0538, 57.6}, {117.29515, 40.0538, 57.8}, {117.2953, 40.05382, 58},
			}),
			Properties: map[string]any{"id": "fixture-21", "bxdl": 21, "direction": 2},
		})
	}

	var features []LineFeature
	var modelIndices []int
	var used [len(codes)]bool
	for _, feature := range data {
		if feature == nil {
			continue
		}
		code := fmt.Sprint(feature.Properties["bxdl"])
		modelIndex := -1
		for i, known := range codes {
			if known == code {
				modelIndex = i
				break
			}
		}
		if modelIndex == -1 {
			continue
		}
		switch feature.Geometry.(type) {
		case *geom.LineString, *geom.MultiLineString:
		default:
			t.Fatalf("feature %v (bxdl=%s): expected a line, got %T", feature.Properties["id"], code, feature.Geometry)
		}
		if bound != nil && !roadGeometryIntersectsBound(feature.Geometry, *bound) {
			continue
		}
		features = append(features, LineFeature{FeatureInput: FeatureInput{
			BuildType: BuildTypeBarrierRigid, Geom: feature.Geometry, Fields: featureFieldsFromGeoJSON(feature.Properties),
		}})
		modelIndices = append(modelIndices, modelIndex)
		used[modelIndex] = true
	}
	if len(features) == 0 {
		t.Fatal("no bxdl=6, 21 or 25 lines in the selected data")
	}

	ctx, err := ResolveTileContextAuto(TileContext{TileID: testName, SRID: 4326, UseENU: true}, nil, features, nil)
	if err != nil {
		t.Fatal(err)
	}
	coords, err := common.NewCoordinatePipeline(ctx)
	if err != nil {
		t.Fatal(err)
	}
	frame, err := aabb.NewENUFrame(ctx.BasePoint[0], ctx.BasePoint[1], ctx.BasePoint[2])
	if err != nil {
		t.Fatal(err)
	}
	var cells []waveSliceCell
	for _, hash := range roadSliceGeohashes(ctx.Region, precision) {
		cells = append(cells, waveSliceCell{hash: hash, boundary: roadSliceProjectedBoundary(frame, geohash.BoundingBox(hash), ctx.BasePoint[2])})
	}

	var templates [len(codes)]string
	var dimensions [len(codes)]common.GuardrailTemplateDimensions
	for i, code := range codes {
		if !used[i] {
			continue
		}
		filename := os.Getenv("MAP3D_TEST_NEW_JERSEY_TEMPLATE_" + code)
		if filename == "" {
			filename = filepath.Join(t.TempDir(), code+".glb")
			writeNewJerseyFixtureTemplate(t, filename, code == "21")
		}
		templates[i], dimensions[i] = filename, newJerseyFixtureDimensions(t, filename)
	}

	batches := make([][len(codes)][]templateRailInstance, len(cells))
	var placed, written [len(codes)]int
	for i, feature := range features {
		modelIndex := modelIndices[i]
		lines, err := coords.ToLocalLine(feature)
		if err != nil {
			t.Fatal(err)
		}
		before := placed[modelIndex]
		for _, line := range lines {
			for _, tr := range common.GuardrailTemplateLine(line, dimensions[modelIndex], featureFieldInt64(feature.Fields, "direction") != 2) {
				instance := templateRailInstance{
					translation: tr.Translation, rotation: tr.Rotation, scale: tr.Scale, feature: i,
				}
				owner := waveCellOwner(templateRailPointAtLength(instance, dimensions[modelIndex].Length, .5), cells)
				if owner < 0 {
					t.Fatalf("feature %v: instance midpoint outside Geohash cells", feature.Fields["id"])
				}
				batches[owner][modelIndex] = append(batches[owner][modelIndex], instance)
				placed[modelIndex]++
			}
		}
		if placed[modelIndex] == before {
			t.Fatalf("feature %v: no nonzero horizontal segments", feature.Fields["id"])
		}
	}

	out := os.Getenv("MAP3D_TEST_OUTPUT_DIR")
	if out == "" {
		out = t.TempDir()
	}
	out = filepath.Join(out, testName)
	root := tilesetJSON{Asset: tilesetAsset{Version: "1.1"}, GeometricError: 100,
		Root: tilesetRoot{GeometricError: 100, Refine: "ADD"}}
	transform := cesium.GenerateTransformMatrixUP(ctx.BasePoint[0], ctx.BasePoint[1], ctx.BasePoint[2], 0)
	root.Root.Transform = transform[:]
	rootBounds := aabb.NewEmptyBox()
	for i, cell := range cells {
		for modelIndex, instances := range batches[i] {
			if len(instances) == 0 {
				continue
			}
			doc := buildTemplateRailDocumentForTest(t, templates[modelIndex], instances, features)
			relative := "tiles/" + cell.hash + "/new-jersey-" + codes[modelIndex] + ".glb"
			filename := filepath.Join(out, filepath.FromSlash(relative))
			if err := os.MkdirAll(filepath.Dir(filename), 0755); err != nil {
				t.Fatal(err)
			}
			if err := gltf.SaveBinary(doc, filename); err != nil {
				t.Fatal(err)
			}
			reopened, err := gltf.Open(filename)
			if err != nil {
				t.Fatal(err)
			}
			if err := waveNormalizeExtensions(reopened); err != nil {
				t.Fatal(err)
			}
			if err := ValidateStructuralMetadataBufferViews(reopened); err != nil {
				t.Fatal(err)
			}
			node := reopened.Nodes[0]
			tr, rotations, scales, ids, ok, err := readInstancedNodeAttributes(reopened, node)
			if err != nil || !ok || len(tr) != len(instances) || len(ids) != len(instances) ||
				node.Extensions["EXT_instance_features"] == nil || reopened.Extensions["EXT_structural_metadata"] == nil {
				t.Fatalf("%s: invalid GPU instances or feature metadata: %v", relative, err)
			}
			for j, instance := range instances {
				if tr[j] != instance.translation || rotations[j] != instance.rotation || scales[j] != instance.scale ||
					waveCellOwner(templateRailPointAtLength(instance, dimensions[modelIndex].Length, .5), cells) != i {
					t.Fatalf("%s: invalid transform or owner for instance %d", relative, j)
				}
			}
			written[modelIndex] += len(tr)
			minv, maxv, err := waveRenderedBounds(reopened)
			if err != nil {
				t.Fatal(err)
			}
			rootBounds.Expand(minv)
			rootBounds.Expand(maxv)
			root.Root.Children = append(root.Root.Children, tilesetRoot{
				BoundingVolume: tilesetBoundingVolume{Box: buildTilesetBox(minv, maxv, TilesetBuildOptions{})},
				Content:        &tilesetContent{URI: relative},
			})
		}
	}
	if written != placed || (input == "" && bound == nil && (written[0] == 0 || written[1] == 0 || written[2] == 0)) {
		t.Fatalf("instance counts: planned=%v written=%v", placed, written)
	}
	root.Root.BoundingVolume.Box = buildTilesetBox(rootBounds.Min, rootBounds.Max, TilesetBuildOptions{})
	encoded, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(out, "tileset.json")
	if err := os.WriteFile(filename, encoded, 0644); err != nil {
		t.Fatal(err)
	}
	t.Logf("%s: %d GLBs, bxdl=6: %d, bxdl=21: %d, bxdl=25: %d instances",
		filename, len(root.Root.Children), written[0], written[1], written[2])
}

func newJerseyFixtureDimensions(t *testing.T, filename string) common.GuardrailTemplateDimensions {
	t.Helper()
	doc, err := gltf.Open(filename)
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Nodes) != 1 || len(doc.Meshes) != 1 || doc.Nodes[0].Mesh == nil || *doc.Nodes[0].Mesh != 0 {
		t.Fatalf("%s: expected a single mesh node", filename)
	}
	node := doc.Nodes[0]
	if node.MatrixOrDefault() != gltf.DefaultMatrix || node.RotationOrDefault() != gltf.DefaultRotation ||
		node.ScaleOrDefault() != gltf.DefaultScale || node.Translation != [3]float64{} ||
		node.Extensions["EXT_mesh_gpu_instancing"] != nil {
		t.Fatalf("%s: expected baked transforms and a static node", filename)
	}
	minv, maxv, err := waveRenderedBounds(doc)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(minv[0]) > .001 || math.Abs(minv[1]) > .001 || maxv[0] <= .001 ||
		math.IsNaN(maxv[0]) || math.IsInf(maxv[0], 0) {
		t.Fatalf("%s: expected a ground-level start at X=0 and positive length along +X", filename)
	}
	return common.GuardrailTemplateDimensions{Length: maxv[0], MinZ: minv[2], MaxZ: maxv[2]}
}

// Generate replaceable visual fixtures from the existing rigid-barrier mesh.
func writeNewJerseyFixtureTemplate(t *testing.T, filename string, withRail bool) {
	t.Helper()
	const height = float32(.81)
	doc := gltf.NewDocument()
	materials := NewMaterialResolver(doc)
	builder := NewSurfaceBuilder(doc, materials, nil, nil, "", 0)
	grey := MaterialRef{Color: "#9B9890", Mode: MaterialModeColor}
	primitives, err := builder.BuildNewJerseyBarrier(LineFeature{
		FeatureInput: FeatureInput{BuildType: BuildTypeBarrierRigid, Fields: FeatureFields{"direction": 2}},
		Width:        .72, Height: height,
		Material: MaterialSet{Top: grey, Side: grey, Bottom: grey},
	}, []LocalLine{{Points: [][3]float32{{0, 0, 0}, {guardrailTemplateLength, 0, 0}}}})
	if err != nil {
		t.Fatal(err)
	}
	setJerseyFixtureMaterial(doc.Materials[*primitives[0].Material], "Concrete", 0, .93)
	if withRail {
		steel, err := materials.ResolveMaterial(MaterialRef{Color: "#A5ADB5", Mode: MaterialModeColor})
		if err != nil {
			t.Fatal(err)
		}
		setJerseyFixtureMaterial(doc.Materials[steel], "Galvanized steel", .85, .38)
		profiles := common.NewProfileFactory()
		for _, member := range []struct {
			startX, endX, baseY, height float32
		}{
			{0, guardrailTemplateLength, height + .25, .08},
			{.18, .26, height, .25},
			{guardrailTemplateLength - .26, guardrailTemplateLength - .18, height, .25},
		} {
			profile := common.Profile2D{Closed: true, Points: [][2]float32{
				{-.04, 0}, {.04, 0}, {.04, member.height}, {-.04, member.height},
			}}
			line := LocalLine{Points: [][3]float32{{member.startX, member.baseY, .35}, {member.endX, member.baseY, .35}}}
			pos, normals, _, indices, err := profiles.SweepProfileMesh(profile, line, common.SweepMeshOptions{CloseCaps: true})
			if err != nil {
				t.Fatal(err)
			}
			primitives = append(primitives, &gltf.Primitive{
				Attributes: gltf.PrimitiveAttributes{
					gltf.POSITION: modeler.WritePosition(doc, pos),
					gltf.NORMAL:   modeler.WriteNormal(doc, normals),
				},
				Indices: gltf.Index(modeler.WriteIndices(doc, indices)), Material: gltf.Index(steel),
			})
		}
	}
	appendPrimitivesAsMesh(doc, primitives)
	if err := gltf.SaveBinary(doc, filename); err != nil {
		t.Fatal(err)
	}
}

func setJerseyFixtureMaterial(material *gltf.Material, name string, metallic, roughness float64) {
	material.Name = name
	material.PBRMetallicRoughness.MetallicFactor = gltf.Float(metallic)
	material.PBRMetallicRoughness.RoughnessFactor = gltf.Float(roughness)
	material.EmissiveFactor = [3]float64{}
	delete(material.Extensions, "KHR_materials_emissive_strength")
}
