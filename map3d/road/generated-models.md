# 按数据库分片生成独立道路 tileset

道路沿用原有编译路线：

1. `traffic_feature.InitTileSetTables` 初始化道路分片表。
2. `traffic_feature.RefineUntilStable` 在数据库中统计并细分，确定最终 geohash 叶子层级。
3. `traffic_feature.GenerateAllGeoHashTile` 读取这些叶子，在导出时生成道路面、线状标线、面状标线和波形护栏 GLB，复用原有 geohash 层级组织逻辑，输出一个道路 `tileset.json`。

道路源使用同一套数据库分片。主 `tileset.json` 引用各道路源按 Geohash 分组的子 tileset。道路配置只包含道路相关源；设备、建筑等使用已有模型的源放到其他 tileset 配置，混合配置会报错。

## 分片和建模的职责

`RefineUntilStable` 只负责空间统计和层级，不生成模型。道路面按原始多边形与格子相交来计数；护栏按线路及其横向截面/立柱占用范围统计，避免细格子将实际模型覆盖的邻格误判为空。业务分类过滤在计数和建模中使用相同规则。

道路细分按 `GeoTable.Threshold` 判断，一个格子的源要素数超过阈值才继续细分，最深沿用 `MAX_GEOHASH_LEVEL`（11）。命令行现有默认阈值为 50。这里统计的是源要素数，不是三角形数或 GLB 字节数。未超过阈值的非空子格子保留为叶子；重建时会删除已经不再需要的旧后代分片。

`GenerateAllGeoHashTile` 的道路分支使用数据库叶子生成 GLB，再组织主 tileset 和各源的子 tileset。需要单独生成 GLB 时，可调用 `GenerateRoadSourceModels(ctx, db, table, leaves, outputDirectory, bound)`，由调用方组织层级。

- 道路面从完整 Polygon(Z)/MultiPolygon(Z) 三角化，再将网格裁切到各叶子格子。
- 护栏按本次范围内读取的完整 LineString(Z)/MultiLineString(Z) 构建链并确定 UV、采样相位，再按最终叶子裁切波板网格。立柱按采样锚点确定唯一归属，保留 GPU instancing。
- 同一个数据库叶子可以在多个 source 中生成模型。子 tileset 内的模型节点引用本 source 的 GLB。父级包围盒在 ECEF 中合并，各 GLB 的 ENU 变换只应用一次。
- 每个 `<source.id>/` 下的 `subtilesets/` 保存子 tileset 的 `node.json`，`tiles/` 保存 GLB。两个目录都使用标准编译的 Geohash 前缀分级。例如，源 ID 为 `dlm` 时，分组 `wtwj1` 的 JSON 为 `dlm/subtilesets/wt/wtw/wtwj1/node.json`，叶子 `wtwj12` 的 GLB 为 `dlm/tiles/wt/wtwj/wtwj12/surface.glb`。
- 子 JSON 按 `partition.splitLevel` 分组（默认 5）。提前停止细分的叶子使用自身 Geohash。新文件准备完成后，发布时清理旧版 `road-models/`、`source-<编号>/` 和上次生成的源目录。未设置源 ID 时使用表名，源目录名必须唯一。

源几何读取时转换成 EPSG:4326 并保留 Z。护栏输入线 Z 为地面高程。`bound` 限定参与细分的格子及相交源要素；跨越范围的原始要素会保留，模型裁切在叶子边界进行，不在项目范围边界重新裁切。因此边缘格子的模型可能稍超出项目 `bound`。数据库读取阶段会先按 `bound` 筛选道路和中心线，不额外查询范围外的护栏链上下文；缩小测试范围可能改变链起点、采样相位或端点归属。正式完整导出应使用覆盖全部数据的范围。

## 配置示例

在道路 tileset 的 `sources` 中配置以下源，示例表名需替换为实际表名；几何列必须具有正确的 PostGIS SRID。

```yaml
lod:
  enabled: true
  lod0:
    geometricError: 120
  lod1:
    geometricError: 35
  lod2:
    geometricError: 7
  lod3:
    geometricError: 0
sources:
  - id: road-surface
    modelSource: generated-road
    table:
      schema: public
      name: road_surface_polygons
      primaryKey: gid
      geometryField: geom
    road:
      buildType: road_surface
      batchSize: 1000
      # texturePath: /data/textures/road.png
      # centerlineTable:
      #   schema: public
      #   name: road_centerlines
      #   primaryKey: hroad_id
      #   geometryField: geom

  - id: wave-barrier
    modelSource: generated-road
    table:
      schema: public
      name: road_wave_lines
      primaryKey: id
      geometryField: geom
    road:
      buildType: road_sidewall
      waveSubtype: wave_two
      posts:
        diameter: 0.114
        topAboveBoardCenter: 0.15
        spacing: 4
        radialSegments: 12
```

几何类型由 `road.buildType` 明确区分。目前支持 `road_surface`、`road_marking`、`road_mark_surface`、`road_sidewall`。原有设备源没有 `road`、`modelSource` 时仍按 `existing` 处理；配置 `road` 而省略 `modelSource` 时识别为 `generated-road`。不会依据 `hdpsidewall` 等表名自动改变旧源。

线状标线源使用 `LineString(Z)` 或 `MultiLineString(Z)`。可在同一个道路 tileset 的 `sources` 中添加以下配置。

```yaml
- id: road-markings
  modelSource: generated-road
  table:
    schema: public
    name: road_marking_lines
    primaryKey: id
    geometryField: geom
  road:
    buildType: road_marking
    marking:
      width: 0.15
      height: 0.05
      widthField: bxkd
      colorField: ys
      dashPatternField: bxbl
      startOffsetField: startoffset
      roadIDField: ldid
      # 可选。用于贴合路面高程。
      surfaceTable:
        schema: public
        name: road_surface_polygons
        primaryKey: gid
        geometryField: geom
```

`marking` 下的配置均可省略。字段未指定时，会按 `width / bxkd`、`color / ys`、`dash_pattern / bxbl`、`startoffset`、`ldid / road_id` 的顺序取值。无有效线宽时使用 `marking.width`（默认 0.15 m），默认抬高 0.05 m。未设置路面表时使用标线自身高程作为基准。路面表用 `road_id` 或 `hroad_id` 关联，按同一项目范围分批读取。

虚线先按完整输入线分段再裁切，跨瓦片延续同一相位。分片计数包含标线展宽可覆盖的邻格。每格模型写入 `<source.id>/tiles/` 下对应 Geohash 的 `marking.glb`。可用 `materials.top` 或 `materialOverrides.road_marking_solid.top`、`materialOverrides.road_marking_dashed.top` 设置材质。

面状标线（箭头、文字、导向标记等）使用 `Polygon(Z)` 或 `MultiPolygon(Z)`。在道路 tileset 的 `sources` 中加入独立的面状标线表。

```yaml
- id: road-mark-surfaces
  modelSource: generated-road
  table:
    schema: public
    name: road_mark_surface
    primaryKey: id
    geometryField: geom
  road:
    buildType: road_mark_surface
    marking:
      colorField: ys
      roadIDField: ldid
      # 可选。使用标线自身高程时可省略。
      surfaceTable:
        schema: public
        name: road_surface_polygons
        primaryKey: gid
        geometryField: geom
```

`marking` 可省略。颜色默认读取 `color` 或 `ys`，缺省为白色。道路关联字段默认读取 `road_id` 或 `ldid`。配置路面表后，投影成功的面状标线沿用插件的 0.05 m 抬高。可以用 `road.materials.top` 为整个源指定统一颜色或纹理。

完整多边形先三角化，再按数据库 Geohash 叶子裁切。每格输出 `mark-surface.glb`，并保留源主键和业务属性。

护栏支持 `wave_two`、`wave_three`、`wave_nose_end`。业务表含其他墙体时，用实际分类字段过滤和映射，例如：

```yaml
road:
  buildType: road_sidewall
  waveSubtypeField: rail_kind
  waveSubtypeMapping:
    two: wave_two
    three: wave_three
    nose: wave_nose_end
  filterField: rail_kind
  filterValues: [two, three, nose]
```

这里的字段及编码仅为示例。映射未包含的类别不会参与统计或建模，过滤值通过 SQL 参数绑定。

岳武项目在同一个 `road_sidewall` 源中使用 `bxdl` 区分波形护栏、新泽西护栏、路缘石和墙体。

```yaml
road:
  buildType: road_sidewall
  waveSubtypeField: bxdl
  waveSubtypeMapping:
    "7": wave_two
    "22": wave_three
    "15": wave_nose_end
    "16": wave_nose_end
    "6": new_jersey
    "21": new_jersey_with_rail
    "25": new_jersey_without_rail
    "1": road_curb
    "5": concrete_wall
    "11": anti_glare_board
  barrierSweeps:
    road_curb: {width: 0.13, height: 0.15}
    concrete_wall: {width: 0.30, height: 1.00}
  newJerseyTemplates:
    new_jersey: networks/models/road/new-jersey-6.glb
    new_jersey_with_rail: networks/models/road/new-jersey-21.glb
    new_jersey_without_rail: networks/models/road/new-jersey-25.glb
  antiGlareTemplates:
    anti_glare_board:
      modelPath: networks/models/road/anti-glare-board.glb
      spacing: 1.0
      startOffset: 0
      yawDeg: 0
```

三个模板使用内嵌材质。路径相对于执行编译命令的工作目录，也可用绝对路径。模型使用米制，glTF `+X` 沿线、`+Y` 向上，地面起端为原点。模型包含静态网格，导出前应将变换应用到网格。编译使用源线的 Z 值和坡度，每个直线段的最后一份模板沿 X 缩放以对齐接缝。同一条线的平面折角根据模板外侧宽度和转角适当延长相邻两段，尖角和短折线限制延长量。GPU 实例按中点归入一个 Geohash 叶子，和其他护栏一起写入 `barrier.glb`。

`anti_glare_board`（`bxdl=11` 防眩设施）通过 `antiGlareTemplates.anti_glare_board` 配置单块防眩板 GLB 模板，按 `spacing`（默认 `1.0` 米）沿线定距实例化摆放。`modelPath` 必填；`startOffset` 为起始偏移（米），`yawDeg` 为绕竖直轴（`+Y`）的附加安装角度（度）。要素属性中的 `spacing`/`interval`、`startoffset`、`yaw_offset`/`yaw_deg` 会优先覆盖配置默认值。模板本地 `+Z` 沿线方向，各实例按自身坐标锚点归入 Geohash 叶子并写入 `barrier.glb`。

路缘石和墙体沿完整原始线扫掠并在网格阶段按 Geohash 裁切，保留源线的 Z、方向和要素 ID。墙体使用带端盖的矩形截面。`barrierSweeps` 的宽高为米，默认值如上。岳武路缘石使用 `lys.png`，墙体使用 `snq_01.png`，可在 `materialOverrides.<子类型>.rail` 中换材质。

随仓库提供的模板沿用简化测试模型。6 和 25 共用相同的混凝土外形，21 加有示意横杆和立柱。三个路径可以分别替换为项目模型。

立柱参数单位为米，`radialSegments` 除外。直径默认/最小 0.114，默认柱顶比波板中心高 0.15；`height` 为显式柱高，优先于自动高度。`lateralOffset` 调整横向位置，零值沿用默认值。未设置纹理时使用颜色材质。道路面的 `hroad_id` 会补充为 `road_id`，用于中心线关联。

旧版 `road.precision` 保留配置兼容，但不再控制主流程分片；实际深度由数据库细分结果决定。含道路源的增量更新会先重新细分再完整导出，以更新受上游链变化影响的下游模型。

## 范围筛选和批量读取

道路分片细分开始前会检查分片表的 `bbox` GiST 与 `(level, parent_hash)` B-tree。道路源、中心线及参与高程投影的参考路面会检查 `ST_Transform(geom, 4326)` 的 geometry GiST 和分页游标的 B-tree。游标已经是可用 B-tree 索引的首列时可直接复用，例如主键索引。护栏与线状标线还会检查距离查询使用的 geography GiST。缺失的索引由编译账号建立。

线状标线分片统计会在同一 SQL 中计算项目范围内的最大搜索半径，先用这一上限筛选候选，再按每条标线的实际宽度统计。

`generateRoadSourceModels` 解析的同一 `bound` 会传给道路源和 `centerlineTable` 的数据库读取。每批查询均使用 `ST_Intersects(ST_Transform(geom,4326), ST_MakeEnvelope(...,4326))`，并保留原有分类过滤；跨越范围边界的要素读取完整几何，不在 SQL 中裁断，也不会把范围外的全表几何读入 Go。

`road.batchSize` 控制每批记录数，默认 1000（省略或设为 0），负数报错；中心线继承对应道路源的批大小。采用原生主键顺序的 `ORDER BY primaryKey ASC LIMIT batchSize`，后续批次追加 `primaryKey > lastKey`，不使用大 OFFSET，也不长期持有覆盖全表结果集的 `Rows()`。`table.primaryKey` 应为真实、非空且唯一的单列主键，默认 `id`；支持常用 bigint、字符串等可排序主键。分页游标保留驱动返回的主键类型，业务属性仍保留大整数精度和 Z。

批量限制的是单次数据库查询及其结果缓冲；当前网格构建仍需要汇总选定范围内的 GeoJSON，并非整个建模过程恒定内存。后续批次查询或解析失败会中止导出，不返回已读的部分集合；取消上下文也会停止后续读取。

## 按模型部位和子类型匹配贴图

`road.materials` 设置 source 默认材质，`road.materialOverrides` 按已解析的模型子类型覆盖对应部位。每个条目选择 `texturePath` 或 `color`，不能同时配置。空条目继承下一优先级，不修改源属性或原始几何。

| buildType | 可配置部位 | 生成器内部材质槽 |
| --- | --- | --- |
| road_surface | top / side / bottom | Top / Side / Bottom |
| road_sidewall | rail / post | Top / Side |

护栏示例：

```yaml
road:
  buildType: road_sidewall
  waveSubtypeField: feature_type
  materials:
    rail:
      texturePath: networks/texture/road/bxhl_2.png
    post:
      color: "#8D949C"
  materialOverrides:
    wave_three:
      rail:
        texturePath: networks/texture/road/sbb.png
    wave_nose_end:
      rail:
        texturePath: networks/texture/road/bd_01.png
```

子类型使用 `waveSubtype`、`waveSubtypeField`、`waveSubtypeMapping` 解析后的 `wave_two`、`wave_three`、`wave_nose_end`，不使用数据库的原始分类编码。三波仅覆盖波板时，立柱继续继承 source 的 `post` 设置。立柱也可配置 `texturePath`，保留原有实例化网格和 UV。鼻端生成器目前没有立柱几何，`post` 不会为其额外创建立柱。

道路面示例：

```yaml
road:
  buildType: road_surface
  materials:
    top:
      texturePath: networks/texture/road/lm.jpeg
    side:
      color: "#888888"
    bottom:
      color: "#555555"
```

道路面还可使用 `materialOverrides.road_surface` 覆盖各部位。当前道路面切片是零厚度网格，实际使用顶面材质；配置 `side`、`bottom` 本身不会增加侧面或底面几何。

每个部位的选择顺序为：**子类型部位 → source 默认部位 → 旧 `texturePath`（适用部位）→ 内置颜色**。覆盖按整个条目选择，设置颜色会替换下层贴图，而不是把两者混在一起。旧 `texturePath` 对道路面仍作用于 top/side/bottom，对护栏仍只作用于 rail；未配置的立柱保持原来的灰色。未知部位、未知覆盖子类型及同时填写纹理与颜色会明确报错，避免配置拼写错误被忽略。贴图相对路径仍相对于程序运行目录，不是 YAML 所在目录。

实际匹配入口为 `road.ResolveRoadMaterials`，由波形护栏的 GeoJSON 转换及道路面切片生成器调用。默认与覆盖材质通过 `RoadModelOptions.Materials`、`MaterialOverrides` 传入；数据库编译适配器负责将配置映射到这两个参数。原有 `TexturePath` 调用方式保持兼容。

## LOD 与显示距离

`lod.enabled: true` 时，每个生成的道路内容按 LOD0 → LOD1 → LOD2 → LOD3 构造 `REPLACE` 链，节点使用各级配置的 `geometricError`。例如上海配置的 `120 / 35 / 7 / 0` 全部写入最终 JSON。各级误差必须有限、非负、严格递减，LOD3 必须为 0。

当前各级引用同一份现场生成的 GLB，不复制文件、不重复建模；尚未生成不同简化程度的几何。因此这些阈值会控制加载/替换层级，但不会带来网格简化或远景文件体积下降。多个道路源分别构造各自的替换链，保留属性和 GPU instancing。

geohash 空间父节点以第一个正 LOD 误差为基值，并逐级放大，避免停留在空节点而看不到道路。`lod.enabled: false` 时只保留 LOD3 内容，空间误差基值默认 128，内容节点仍为 0。原有设备模型的误差规则保持不变。

`modelFolder`、`localFirst`、`minioFallback` 属于已有设备/建筑模型的获取配置，道路源不读取这些目录或 MinIO 模型。生成报告的 `lod` 记录实际阈值和可用模型组数；共用的 GLB 文件及字节数只在 LOD3 计入一次。

## 道路面切片性能

道路面网格三角化后，在共享 ENU 的 XZ 平面建立 mesh 包围盒层次索引。每个 geohash 先查找可能相交的网格，再使用原有精确裁剪器处理；候选按原始要素、网格顺序排序，保留几何、属性 ID、UV 和法线。索引按网格包围盒相交筛选，长道路跨格时不会因中心点或原始顶点不在格内而丢失。

空格子直接跳过运行时和 GLB 文档创建。瓦片包围盒直接根据裁剪后的 float32 顶点计算，使用相同的 ENU 变换和 padding，不再为校验和计算包围盒将刚写出的 GLB 再读取两遍。

进度统计包括空格子，完成时输出全部 hash 的 100% 进度；结束日志的 `Road slice candidates` 给出实际候选 mesh-cell 对数、全扫描对数以及 hash 阶段耗时，可用于观察当前数据的裁剪量是否已经大幅减少。

可运行 `go test ./map3d/road -run '^$' -bench '^BenchmarkRoadSurfaceCandidateClipping$' -benchmem` 比较全扫描和索引查询的裁剪基准。该基准不包含三角化、贴图读取、编码和文件写入，不应当作整个编译过程的加速比。当前索引粒度是 mesh；单个超大网格仍会在其候选格子中执行逐三角形裁剪。

## 直接使用道路包

不经过数据库的调用者可使用统一入口：

```go
result, err := road.BuildRoadModelSlices(ctx, road.RoadModelInput{
    Features: features,
    Centerlines: centerlines, // 道路面可选
}, road.RoadModelOptions{
    BuildType: road.BuildTypeRoadSurface,
    OutputDir: outputDir,
    Geohashes: leafHashes, // 支持 3–11 级混合叶子，不能重叠
    ModelsOnly: true,
})
```

此模式只生成 `result.Tiles` 中的 GLB，每项返回 `Geohash`、`GLBPath`、局部 `Box` 和 ENU `Transform`，调用者负责组织层级。显式空叶子不会回退到固定精度。保留原有独立试验入口：省略 `Geohashes`、`ModelsOnly` 时，按 `Precision`（4–7，默认 6）生成单独的固定精度 tileset。主道路编译不使用该试验路径。

新增道路设施时，在统一入口中增加生成器分派，并在 `traffic_feature.ResolveModelSource` 开放对应类型；根据设施实际占用范围补充分片统计方式。原有设备 GLB 加载流程无需参与。
