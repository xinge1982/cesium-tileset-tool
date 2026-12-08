package traffic_feature

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"cesium-tileset-tool/config"
)

func TestTileModelRelativePath(t *testing.T) {
	tests := []struct {
		geohash string
		lod     int
		want    string
	}{
		{geohash: "wtw", lod: 0, want: "tiles/w/wtw/lod0.glb"},
		{geohash: "wtw3", lod: 1, want: "tiles/wt/wtw3/lod1.glb"},
		{geohash: "wtw3s", lod: 2, want: "tiles/wt/wtw/wtw3s/lod2.glb"},
		{geohash: "wtw3sjq", lod: 3, want: "tiles/wt/wtw3/wtw3s/wtw3sjq/lod3.glb"},
		{geohash: "wtw3sjq9", lod: 3, want: "tiles/wt/wtw3/wtw3sj/wtw3sjq9/lod3.glb"},
	}

	for _, tt := range tests {
		t.Run(tt.geohash, func(t *testing.T) {
			if got := tileModelRelativePath(tt.geohash, tt.lod); got != tt.want {
				t.Fatalf("tileModelRelativePath(%q, %d) = %q, want %q", tt.geohash, tt.lod, got, tt.want)
			}
		})
	}
}

func TestGeoHashModelGroupKeyIncludesTableName(t *testing.T) {
	first := &GeoHashModel{TableName: "hdtraffic_sign", Model: "shared.glb"}
	second := &GeoHashModel{TableName: "hdpole", Model: "shared.glb"}
	models := make(map[string][]*GeoHashModel)
	appendGeoHashModelsByGroup(models, first, second)

	if len(models) != 2 {
		t.Fatalf("models with the same file name from different tables must use separate groups: %+v", models)
	}
	if len(models["hdtraffic_sign|shared.glb"]) != 1 || len(models["hdpole|shared.glb"]) != 1 {
		t.Fatal("unexpected TableName|Model grouping keys")
	}
}

func TestEnsureLocalLODModelDirectories(t *testing.T) {
	cfg := &config.Config{NetworkFolder: t.TempDir()}
	lod := config.TilesetLODConfig{LOD3: config.TilesetLODLevelConfig{LocalFirst: true}}
	levels := []tileLODLevel{
		{Level: 0, ModelFolder: "lod0", GeometricError: 200},
		{Level: 1, ModelFolder: "lod1", GeometricError: 80},
		{Level: 2, ModelFolder: "lod2", GeometricError: 25},
		{Level: 3, ModelFolder: "lod3", GeometricError: 0},
	}

	if err := ensureLocalLODModelDirectories(cfg, lod, levels); err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{"lod0", "lod1", "lod2", "lod3"} {
		info, err := os.Stat(filepath.Join(cfg.NetworkFolder, folder))
		if err != nil || !info.IsDir() {
			t.Fatalf("LOD model folder %q was not created", folder)
		}
	}
}

func TestLoadLODModelsBySourceCopiesLOD3Model(t *testing.T) {
	networkFolder := t.TempDir()
	cfg := &config.Config{NetworkFolder: networkFolder}
	level := tileLODLevel{Level: 2, ModelFolder: "lod2", GeometricError: 25}
	original := &GeoHashModel{
		Id: "1", TableName: "hdtraffic_sign", Model: "sign/simple.glb",
		Gltf: &GltfModel{Name: "sign/simple.glb", Content: []byte("lod3-model")},
	}
	source := make(map[string][]*GeoHashModel)
	appendGeoHashModelsByGroup(source, original)
	geoTable := GeoTable{TilesetSources: map[string]config.TilesetSourceConfig{
		"hdtraffic_sign": {LOD: config.TilesetSourceLODConfig{LOD2ModelMode: "copy-lod3"}},
	}}
	cache := &localLODModelCache{models: make(map[string]*GltfModel)}

	loaded, err := loadLODModelsBySource(cfg, geoTable, level, source, cache)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 {
		t.Fatalf("expected one copied model group, got %d", len(loaded))
	}
	modelPath := filepath.Join(networkFolder, "lod2", "hdtraffic_sign", "sign", "simple.glb")
	content, err := os.ReadFile(modelPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "lod3-model" {
		t.Fatalf("unexpected copied model content %q", content)
	}
}

func TestLoadLODModelsBySourceReusesLOD3WithoutCopy(t *testing.T) {
	networkFolder := t.TempDir()
	cfg := &config.Config{NetworkFolder: networkFolder}
	level := tileLODLevel{Level: 2, ModelFolder: "lod2", GeometricError: 25}
	original := &GeoHashModel{
		Id: "1", TableName: "hdgantry", Model: "gantry.glb",
		Gltf: &GltfModel{Name: "gantry.glb", Content: []byte("lod3-model")},
	}
	source := make(map[string][]*GeoHashModel)
	appendGeoHashModelsByGroup(source, original)
	geoTable := GeoTable{TilesetSources: map[string]config.TilesetSourceConfig{
		"hdgantry": {LOD: config.TilesetSourceLODConfig{LOD2ModelMode: "reuse-lod3"}},
	}}
	cache := &localLODModelCache{models: make(map[string]*GltfModel)}

	loaded, err := loadLODModelsBySource(cfg, geoTable, level, source, cache)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 {
		t.Fatalf("expected one reused model group, got %d", len(loaded))
	}
	modelPath := filepath.Join(networkFolder, "lod2", "hdgantry", "gantry.glb")
	if _, err := os.Stat(modelPath); !os.IsNotExist(err) {
		t.Fatalf("reuse-lod3 unexpectedly created %s", modelPath)
	}
}

func TestResolveLODModelModeByPrefix(t *testing.T) {
	lod := config.TilesetSourceLODConfig{
		LOD2ModelMode:     "copy-lod3-by-prefix",
		LOD2ModelPrefixes: []string{"sxj_", "device/camera/"},
		LOD2UnmatchedMode: "local",
	}
	tests := []struct {
		name      string
		modelName string
		want      string
	}{
		{name: "file prefix", modelName: "sxj_camera.glb", want: "copy-lod3"},
		{name: "path prefix", modelName: "device/camera/model.glb", want: "copy-lod3"},
		{name: "windows path", modelName: `device\camera\model.glb`, want: "copy-lod3"},
		{name: "unmatched", modelName: "other/model.glb", want: "local"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveLODModelMode(lod, 2, tt.modelName)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("resolveLODModelMode(%q) = %q, want %q", tt.modelName, got, tt.want)
			}
		})
	}
}

func TestResolveLODModelModeRejectsInvalidUnmatchedMode(t *testing.T) {
	lod := config.TilesetSourceLODConfig{
		LOD2ModelMode:     "copy-lod3-by-prefix",
		LOD2ModelPrefixes: []string{"sxj_"},
		LOD2UnmatchedMode: "invalid",
	}
	if _, err := resolveLODModelMode(lod, 2, "other.glb"); err == nil {
		t.Fatal("expected invalid lod2UnmatchedMode to be rejected")
	}
}

func TestResolveLODModelModeForEveryConfiguredLevel(t *testing.T) {
	lod := config.TilesetSourceLODConfig{
		LOD0ModelMode:     "copy-lod3-by-prefix",
		LOD0ModelPrefixes: []string{"lod0_"},
		LOD0UnmatchedMode: "skip",
		LOD1ModelMode:     "reuse-lod3",
		LOD2ModelMode:     "copy-lod3",
	}
	tests := []struct {
		name      string
		level     int
		modelName string
		want      string
	}{
		{name: "lod0 matching prefix", level: 0, modelName: "lod0_sign.glb", want: "copy-lod3"},
		{name: "lod0 unmatched", level: 0, modelName: "sign.glb", want: "skip"},
		{name: "lod1", level: 1, modelName: "sign.glb", want: "reuse-lod3"},
		{name: "lod2", level: 2, modelName: "sign.glb", want: "copy-lod3"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveLODModelMode(lod, tt.level, tt.modelName)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("LOD%d mode = %q, want %q", tt.level, got, tt.want)
			}
		})
	}
}

func TestResolveLODModelModeDefaultsToLocal(t *testing.T) {
	for level := 0; level <= 2; level++ {
		got, err := resolveLODModelMode(config.TilesetSourceLODConfig{}, level, "model.glb")
		if err != nil {
			t.Fatal(err)
		}
		if got != "local" {
			t.Fatalf("LOD%d default mode = %q, want local", level, got)
		}
	}
}

func TestEnsureLocalLODModelDirectoriesRejectsInvalidErrors(t *testing.T) {
	cfg := &config.Config{NetworkFolder: t.TempDir()}
	lod := config.TilesetLODConfig{}
	levels := []tileLODLevel{
		{Level: 0, ModelFolder: "lod0", GeometricError: 80},
		{Level: 1, ModelFolder: "lod1", GeometricError: 80},
		{Level: 3, GeometricError: 0},
	}

	if err := ensureLocalLODModelDirectories(cfg, lod, levels); err == nil {
		t.Fatal("expected equal geometricError values to be rejected")
	}
}

func TestBuildLODNodeChain(t *testing.T) {
	transform := [16]float64{1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1}
	region := [6]float64{121.0, 31.0, 121.001, 31.001, 10, 20}
	lods := []builtTileLOD{
		{level: tileLODLevel{Level: 0, GeometricError: 200}, uri: "lod0.glb", built: &BuildModel{Region: region, Transform: transform}},
		{level: tileLODLevel{Level: 2, GeometricError: 25}, uri: "lod2.glb", built: &BuildModel{Region: region, Transform: transform}},
	}

	root := buildLODNodeChain(&GeoHashTile{Geohash: "wtw3", Level: 4}, lods, "20260911")
	if root == nil || root.Content == nil || root.Content.Uri != "lod0.glb?t=20260911" {
		t.Fatal("LOD0 root node was not generated")
	}
	if root.Refine != "REPLACE" || root.GeometricError != 200 || root.Transform == nil {
		t.Fatal("LOD0 root node has invalid refinement properties")
	}
	if len(root.Children) != 1 {
		t.Fatal("expected one child LOD node")
	}
	leaf := root.Children[0]
	if leaf.Content == nil || leaf.Content.Uri != "lod2.glb?t=20260911" {
		t.Fatal("LOD2 leaf node was not generated")
	}
	if leaf.Refine != "REPLACE" || leaf.GeometricError != 0 || leaf.Transform != nil {
		t.Fatal("deepest available LOD must be a zero-error leaf inheriting its transform")
	}
}

func TestWriteExternalTilesetsSplitsAtConfiguredGeohashLevel(t *testing.T) {
	output := t.TempDir()
	transform := [16]float64{1, 0, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 10, 20, 30, 1}
	leaf := &TileNode{
		BoundingVolume: BoundingVolume{Box: [12]float64{1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0}},
		Content:        &TileContent{Uri: "tiles/wt/wtw/wtwj1/lod0.glb?t=1"},
		GeometricError: 100,
		Transform:      &transform,
		Refine:         "REPLACE",
		Level:          5,
		Geohash:        "wtwj1",
	}
	root := &TileNode{
		BoundingVolume: BoundingVolume{Box: leaf.BoundingVolume.Box},
		Children:       []*TileNode{leaf},
		GeometricError: 200,
		Refine:         "ADD",
		Level:          2,
		Geohash:        "root",
	}
	tileset := &Tileset{Root: root, GeometricError: root.GeometricError}
	tileset.Asset.Version = "1.1"

	count, err := writeExternalTilesets(tileset, output, 5, "20260919")
	if err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("external tileset count = %d, want 1", count)
	}
	placeholder := tileset.Root.Children[0]
	if placeholder.Content == nil || placeholder.Content.Uri != "subtilesets/wt/wtw/wtwj1/node.json?t=20260919" {
		t.Fatalf("unexpected external tileset reference: %+v", placeholder.Content)
	}
	if placeholder.Transform == nil || len(placeholder.Children) != 0 {
		t.Fatal("external tileset placeholder did not preserve transform or still contains children")
	}

	subdir := filepath.Join(output, "subtilesets", "wt", "wtw", "wtwj1")
	data, err := os.ReadFile(filepath.Join(subdir, "node.json"))
	if err != nil {
		t.Fatal(err)
	}
	var external Tileset
	if err := json.Unmarshal(data, &external); err != nil {
		t.Fatal(err)
	}
	if external.Root == nil || external.Root.Content == nil {
		t.Fatal("external tileset root content is missing")
	}
	if external.Root.Content.Uri != "../../../../tiles/wt/wtw/wtwj1/lod0.glb?t=1" {
		t.Fatalf("external GLB URI was not rebased: %s", external.Root.Content.Uri)
	}
	if external.Root.Transform != nil {
		t.Fatal("external root transform must be inherited from its placeholder")
	}
	if _, err := os.Stat(filepath.Join(subdir, "tileset.json")); !os.IsNotExist(err) {
		t.Fatalf("expected only node.json in the external tileset directory, got %v", err)
	}
}

func TestUpdateSplitTilesetNodesUsesReferencedFilename(t *testing.T) {
	for _, name := range []string{"node.json", "tileset.json"} {
		t.Run(name, func(t *testing.T) {
			const hash = "wtwj1"
			const relativeDir = "subtilesets/wt/wtw/wtwj1/"
			output := t.TempDir()
			dir := filepath.Join(output, filepath.FromSlash(relativeDir))
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			original := []byte(`{"root":{"geohash":"wtwj1"}}`)
			// Simulate a rebuilt shard coexisting with the file from an earlier build.
			for _, filename := range []string{"node.json", "tileset.json"} {
				if err := os.WriteFile(filepath.Join(dir, filename), original, 0644); err != nil {
					t.Fatal(err)
				}
			}
			root := &Tileset{Root: &TileNode{Children: []*TileNode{{
				Geohash: hash, Content: &TileContent{Uri: relativeDir + name + "?t=old"},
			}}}}
			changes := map[string]*TileNode{hash: {Content: &TileContent{Uri: "tiles/new.glb?t=new"}}}
			if err := updateSplitTilesetNodes(root, changes, output, 5, time.Now()); err != nil {
				t.Fatal(err)
			}
			for _, filename := range []string{"node.json", "tileset.json"} {
				data, err := os.ReadFile(filepath.Join(dir, filename))
				if err != nil {
					t.Fatal(err)
				}
				if filename != name {
					if string(data) != string(original) {
						t.Fatalf("updated unreferenced file %s", filename)
					}
					continue
				}
				var shard Tileset
				if err := json.Unmarshal(data, &shard); err != nil {
					t.Fatal(err)
				}
				if shard.Root.Content == nil || shard.Root.Content.Uri != "../../../../tiles/new.glb?t=new" {
					t.Fatalf("updated file %s does not resolve the GLB: %+v", filename, shard.Root.Content)
				}
			}
		})
	}
}

func TestModelsWithGLTFContentFiltersOnlyLOD3BuildInput(t *testing.T) {
	missing := &GeoHashModel{
		Id: "1", TableName: ServiceAreasTileTableName, Model: "1.glb",
	}
	empty := &GeoHashModel{
		Id: "2", TableName: ServiceAreasTileTableName, Model: "2.glb",
		Gltf: &GltfModel{},
	}
	available := &GeoHashModel{
		Id: "3", TableName: ServiceAreasTileTableName, Model: "3.glb",
		Gltf: &GltfModel{Content: []byte("lod3")},
	}
	source := map[string][]*GeoHashModel{
		"missing": []*GeoHashModel{missing},
		"mixed":   []*GeoHashModel{empty, available},
	}

	filtered := modelsWithGLTFContent(source)
	if len(filtered) != 1 || len(filtered["mixed"]) != 1 || filtered["mixed"][0] != available {
		t.Fatalf("unexpected filtered LOD3 models: %+v", filtered)
	}
	if len(source) != 2 || len(source["missing"]) != 1 || source["missing"][0] != missing {
		t.Fatal("filtering LOD3 models mutated the lower-LOD lookup source")
	}
}

func TestLoadLocalLODModelsWithoutLOD3Content(t *testing.T) {
	networkFolder := t.TempDir()
	modelPath := filepath.Join(
		networkFolder, "lod0", ServiceAreasTileTableName, "1.glb",
	)
	if err := os.MkdirAll(filepath.Dir(modelPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelPath, []byte("local-lod0"), 0644); err != nil {
		t.Fatal(err)
	}

	instance := &GeoHashModel{
		Id: "1", TableName: ServiceAreasTileTableName, Model: "1.glb",
	}
	source := make(map[string][]*GeoHashModel)
	appendGeoHashModelsByGroup(source, instance)
	loaded, err := loadLocalLODModels(
		&config.Config{NetworkFolder: networkFolder},
		tileLODLevel{Level: 0, ModelFolder: "lod0", GeometricError: 120},
		source,
		&localLODModelCache{models: make(map[string]*GltfModel)},
	)
	if err != nil {
		t.Fatal(err)
	}
	group := loaded[geoHashModelGroupKey(instance)]
	if len(group) != 1 || group[0].Gltf == nil || string(group[0].Gltf.Content) != "local-lod0" {
		t.Fatalf("local LOD0 was not loaded without LOD3 content: %+v", group)
	}
	if instance.Gltf != nil {
		t.Fatal("loading local LOD0 mutated the source instance")
	}
}

func TestGeohashGeometricErrorUsesConfiguredLODBase(t *testing.T) {
	lod := config.TilesetLODConfig{
		Enabled: true,
		LOD0:    config.TilesetLODLevelConfig{ModelFolder: "lod0", GeometricError: 100},
		LOD1:    config.TilesetLODLevelConfig{ModelFolder: "lod1", GeometricError: 40},
		LOD2:    config.TilesetLODLevelConfig{ModelFolder: "lod2", GeometricError: 16},
		LOD3:    config.TilesetLODLevelConfig{GeometricError: 0},
	}
	levels := configuredTileLODLevels(lod)
	if len(levels) != 4 || levels[0].GeometricError != 100 || levels[1].GeometricError != 40 || levels[2].GeometricError != 16 || levels[3].GeometricError != 0 {
		t.Fatalf("unexpected configured LOD levels: %+v", levels)
	}
	if got := geohashGeometricErrorBase(levels); got != 100 {
		t.Fatalf("geohashGeometricErrorBase() = %v, want 100", got)
	}

	box := BoundingVolume{Box: [12]float64{1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0}}
	lod0 := &TileNode{
		BoundingVolume: box,
		Content:        &TileContent{Uri: "lod0.glb"},
		GeometricError: 100,
		Refine:         "REPLACE",
	}
	geohashParent := &TileNode{
		BoundingVolume: box,
		Children:       []*TileNode{lod0},
		Refine:         "ADD",
	}
	root := &TileNode{
		BoundingVolume: box,
		Children:       []*TileNode{geohashParent},
		Refine:         "ADD",
	}

	refreshGeoHashTileBound(root, geohashGeometricErrorBase(levels))

	if geohashParent.GeometricError != 200 {
		t.Fatalf("Geohash parent geometricError = %v, want 200", geohashParent.GeometricError)
	}
	if root.GeometricError != 400 {
		t.Fatalf("root geometricError = %v, want 400", root.GeometricError)
	}
	if lod0.GeometricError != 100 {
		t.Fatalf("configured LOD0 geometricError changed to %v", lod0.GeometricError)
	}
}

func TestGeohashGeometricErrorBaseFallsBackForZeroErrorLOD(t *testing.T) {
	levels := []tileLODLevel{{Level: 3, GeometricError: 0}}
	if got := geohashGeometricErrorBase(levels); got != 1 {
		t.Fatalf("geohashGeometricErrorBase() = %v, want 1", got)
	}
}

func TestLoadLocalLODModelsUsesDatabaseModelPath(t *testing.T) {
	networkFolder := t.TempDir()
	modelPath := filepath.Join(networkFolder, "lod1", "bridge", "simple.glb")
	if err := os.MkdirAll(filepath.Dir(modelPath), 0755); err != nil {
		t.Fatal(err)
	}
	wantContent := []byte("local-lod-model")
	if err := os.WriteFile(modelPath, wantContent, 0644); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{NetworkFolder: networkFolder}
	level := tileLODLevel{Level: 1, ModelFolder: "lod1", GeometricError: 80}
	original := &GeoHashModel{Id: "1", TableName: "hdgantry", Model: "bridge/simple.glb", Gltf: &GltfModel{Content: []byte("minio-lod3")}}
	groupKey := geoHashModelGroupKey(original)
	source := map[string][]*GeoHashModel{groupKey: []*GeoHashModel{original}}
	cache := &localLODModelCache{models: make(map[string]*GltfModel)}

	loaded, err := loadLocalLODModels(cfg, level, source, cache)
	if err != nil {
		t.Fatal(err)
	}
	instances := loaded[groupKey]
	if len(instances) != 1 || string(instances[0].Gltf.Content) != string(wantContent) {
		t.Fatal("local LOD model content was not loaded")
	}
	if string(original.Gltf.Content) != "minio-lod3" {
		t.Fatal("loading a local LOD mutated the LOD3 source instance")
	}
}
