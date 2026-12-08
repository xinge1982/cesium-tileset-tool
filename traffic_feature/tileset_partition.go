package traffic_feature

import (
	"cesium-tileset-tool/config"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mmcloughlin/geohash"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/errgroup"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// tileset 分片记录表
type TileSetPartition struct {
	ID          uint      `gorm:"column:id;primaryKey" json:"id"`
	Geohash     string    `gorm:"column:geohash;type:text;not null" json:"geohash"`
	Level       int16     `gorm:"column:level;not null" json:"level"`
	BBox        string    `gorm:"column:bbox;type:geometry(Polygon,4326);not null" json:"bbox"`
	TotalCount  int       `gorm:"column:total_count;default:0" json:"totalCount"`
	ParentHash  *string   `gorm:"column:parent_hash;type:text" json:"parentHash"`
	NeedRefine  bool      `gorm:"column:need_refine;default:false" json:"needRefine"`
	Refined     bool      `gorm:"column:refined;default:false" json:"refined"`
	Active      bool      `gorm:"column:active;default:true" json:"active"`
	Merged      bool      `gorm:"column:merged;default:false" json:"merged"`
	UpdatedTime time.Time `gorm:"column:update_time;autoUpdateTime" json:"updatedTime"`
}

type GeoCount struct {
	Geohash string
	Count   int
}

type projectBound struct {
	MinLng float64
	MinLat float64
	MaxLng float64
	MaxLat float64
}

func parseProjectBound(boundStr string) (projectBound, error) {
	values := strings.Split(boundStr, ",")
	if len(values) != 4 {
		return projectBound{}, fmt.Errorf("项目范围Bound未正确配置，应为 west,south,east,north")
	}
	numbers := make([]float64, 4)
	for i, value := range values {
		number, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
			return projectBound{}, fmt.Errorf("项目范围Bound第%d项不是有效数字: %q", i+1, value)
		}
		numbers[i] = number
	}
	bound := projectBound{numbers[0], numbers[1], numbers[2], numbers[3]}
	if bound.MinLng >= bound.MaxLng || bound.MinLat >= bound.MaxLat {
		return projectBound{}, fmt.Errorf("项目范围Bound顺序无效，应为 west < east 且 south < north")
	}
	return bound, nil
}

func (bound projectBound) args() []interface{} {
	return []interface{}{bound.MinLng, bound.MinLat, bound.MaxLng, bound.MaxLat}
}

func geohashIntersectsBound(hash string, bound projectBound) bool {
	box := geohash.BoundingBox(hash)
	return box.MaxLng >= bound.MinLng && box.MinLng <= bound.MaxLng &&
		box.MaxLat >= bound.MinLat && box.MinLat <= bound.MaxLat
}

type GeoTable struct {
	PartitionTableName string
	TilesetSplitLevel  int
	GeoTableNames      []string
	Threshold          int
	TilesetSources     map[string]config.TilesetSourceConfig
	LOD                config.TilesetLODConfig
}

const (
	MinTileSetLevel int16 = 3
)

const tilesetRefinementReportFilename = "tileset-refinement-report.json"

type refinementLevelStats struct {
	Level                  int16 `json:"level"`
	ChildLevel             int16 `json:"childLevel"`
	PartitionsToRefine     int   `json:"partitionsToRefine"`
	ChildPartitionsBefore  int64 `json:"childPartitionsBefore"`
	ChildPartitionsAfter   int64 `json:"childPartitionsAfter"`
	ChildPartitionsCreated int64 `json:"childPartitionsCreated"`
	ChildPartitionsRemoved int64 `json:"childPartitionsRemoved"`
	DurationMilliseconds   int64 `json:"durationMilliseconds"`
}

type refinementTableStats struct {
	PartitionTable                 string                 `json:"partitionTable"`
	SourceTables                   []string               `json:"sourceTables"`
	Threshold                      int                    `json:"threshold"`
	MinLevel                       int16                  `json:"minLevel"`
	MaxLevel                       int16                  `json:"maxLevel"`
	PartitionsBefore               int64                  `json:"partitionsBefore"`
	PartitionsAfter                int64                  `json:"partitionsAfter"`
	PartitionsCreated              int64                  `json:"partitionsCreated"`
	PartitionsRemoved              int64                  `json:"partitionsRemoved"`
	InitialCountUpdateMilliseconds int64                  `json:"initialCountUpdateMilliseconds"`
	DurationMilliseconds           int64                  `json:"durationMilliseconds"`
	Levels                         []refinementLevelStats `json:"levels"`
}

type tilesetRefinementReport struct {
	Version              int                    `json:"version"`
	Status               string                 `json:"status"`
	Error                string                 `json:"error,omitempty"`
	Bound                string                 `json:"bound"`
	OutputDirectory      string                 `json:"outputDirectory"`
	StartedAt            string                 `json:"startedAt"`
	CompletedAt          string                 `json:"completedAt"`
	DurationMilliseconds int64                  `json:"durationMilliseconds"`
	TablesProcessed      int                    `json:"tablesProcessed"`
	LevelsProcessed      int                    `json:"levelsProcessed"`
	PartitionsBefore     int64                  `json:"partitionsBefore"`
	PartitionsAfter      int64                  `json:"partitionsAfter"`
	PartitionsCreated    int64                  `json:"partitionsCreated"`
	PartitionsRemoved    int64                  `json:"partitionsRemoved"`
	Tables               []refinementTableStats `json:"tables"`
}

type TileSetHash struct {
	GeoHash string         `json:"geoHash"`
	Bbox    string         `json:"bbox"`
	Center  string         `json:"center"`
	Models  []TileSetModel `json:"models"`
}

type TileSetModel struct {
	Model    string  `json:"model"`
	ObjAngle float64 `json:"objAngle"`
	Location string  `json:"location"`
}

// PartitionTableName 设置表名
// 复用 TileSetPartition

var AllTiles = []GeoTable{}

const (
	SignTileTableName               string = "hdtraffic_sign"
	QbbTileTableName                string = "hdtraffic_qbb"
	DeviceTileTableName             string = "hdtraffic_ene"
	DeviceSfzTileTableName          string = "hdtraffic_ene_sfz"
	DeviceFwqTileTableName          string = "hdtraffic_ene_fwq"
	PoleTileTableName               string = "hdpole"
	LightPoleTileTableName          string = "hdpole_ld"
	GantryTileTableName             string = "hdgantry"
	BridgeTileTableName             string = "hdtraffic_bridges"
	RoadSideFacilityTileTableName   string = "hdroad_side_facility"
	ServiceEquAreaTileTableName     string = "hdservice_equ_area"
	RenderTollBuildingTileTableName string = "render_toll_building"
	RenderUprightTileTableName      string = "render_upright_point"
	TollNameTileTableName           string = "toll_name"
	LittlePolesTileTableName        string = "aa_xxb_model"
	ServiceAreasTileTableName       string = "hdservice_area"
	BillboardsTileTableName         string = "hd_road_side_billboard"

	MAX_GEOHASH_LEVEL int16 = 11
	MIN_GEOHASH_LEVEL int16 = 3

	MAX_TILE_MODEL_COUNT int = 100
)

func initTileSetPartitions(db *gorm.DB, minLng, minLat, maxLng, maxLat float64, tableName string, level int16) error {
	// 示例：初始化根级分片
	rootGeohashes := generateGeohashesInBounds(minLng, minLat, maxLng, maxLat, level)
	if err := initRootPartitions(db, tableName, level, rootGeohashes); err != nil {
		log.Errorf("failed to init root partitions: %v", err)
		return err
	}

	log.Println("生成 geohash 数量:", len(rootGeohashes))
	log.Println(rootGeohashes)
	return nil
}

// 初始化根级分片
func initRootPartitions(db *gorm.DB, tableName string, level int16, rootGeohashes []string) error {
	now := time.Now()
	for _, gh := range rootGeohashes {
		// 这里假设 BBox 用 WKT 表示
		parentHash := ""
		if len(gh) > 0 {
			parentHash = gh[:len(gh)-1]
		}
		bbox := geohashToBBoxWKT(gh) // 自己实现 geohash -> bbox WKT
		p := TileSetPartition{
			Geohash:     gh,
			Level:       level,
			BBox:        bbox,
			ParentHash:  &parentHash,
			UpdatedTime: now,
		}
		errC := db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "geohash"}, {Name: "level"}}, // 冲突判断条件
			DoNothing: true,                                                // 冲突时不做任何操作
		}).
			Table(tableName).
			Create(&p).Error
		if errC != nil {
			return errC
		}
	}
	return nil
}

// geohashToBBoxWKT 将 geohash 转为 WKT POLYGON 字符串
func geohashToBBoxWKT(gh string) string {
	// 获取 geohash 的 bbox (minLat, maxLat, minLng, maxLng)
	box := geohash.BoundingBox(gh)

	// WKT 格式：POLYGON((lng lat, lng lat, lng lat, lng lat, lng lat))
	wkt := fmt.Sprintf(
		"POLYGON((%f %f, %f %f, %f %f, %f %f, %f %f))",
		box.MinLng, box.MinLat,
		box.MinLng, box.MaxLat,
		box.MaxLng, box.MaxLat,
		box.MaxLng, box.MinLat,
		box.MinLng, box.MinLat, // 闭合第一个点
	)
	return wkt
}

// geohashCellSize 返回指定 level 的经纬度 cell 大小
func geohashCellSize(level int) (latErr, lngErr float64, err error) {
	// 手动表格（只列出常用前12级）
	latErrTable := []float64{
		22.5, 11.25, 5.625, 2.813, 1.40625, 0.703125,
		0.3515625, 0.17578125, 0.087890625, 0.0439453125,
		0.02197265625, 0.010986328125,
	}
	lngErrTable := []float64{
		22.5, 22.5, 5.625, 5.625, 1.40625, 1.40625,
		0.3515625, 0.3515625, 0.087890625, 0.087890625,
		0.02197265625, 0.02197265625,
	}

	if level <= 0 || level > len(latErrTable) {
		return 0, 0, fmt.Errorf("unsupport level:%d", level)
	}
	return latErrTable[level-1], lngErrTable[level-1], nil
}

// generateGeohashesInBounds 生成指定范围的 geohash 列表
func generateGeohashesInBounds(minLng, minLat, maxLng, maxLat float64, level int16) []string {
	var result []string

	// 计算geohash尺寸（约数）
	box := geohash.BoundingBox(geohash.EncodeWithPrecision((minLat+maxLat)/2, (minLng+maxLng)/2, uint(level)))
	latStep := box.MaxLat - box.MinLat
	lonStep := box.MaxLng - box.MinLng

	for lat := minLat; lat <= maxLat; lat += latStep {
		for lon := minLng; lon <= maxLng; lon += lonStep {
			h := geohash.EncodeWithPrecision(lat, lon, uint(level))
			result = append(result, h)
		}
	}

	return unique(result)
}

// 去重函数
func unique(input []string) []string {
	seen := make(map[string]struct{})
	var result []string
	for _, s := range input {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			result = append(result, s)
		}
	}
	return result
}

func InitTileSetTables(db *gorm.DB, boundStr string) error {
	bound, err := parseProjectBound(boundStr)
	if err != nil {
		return err
	}
	for _, table := range AllTiles {
		if _, sourceErr := roadModelSources(table); sourceErr != nil {
			return sourceErr
		}
		if len(table.GeoTableNames) == 0 {
			continue
		}
		hasTable := db.Migrator().HasTable(table.PartitionTableName)
		if !hasTable {
			if err := db.Table(table.PartitionTableName).AutoMigrate(&TileSetPartition{}); err != nil {
				return err
			}
			db.Exec(fmt.Sprintf("ALTER TABLE %s ADD CONSTRAINT unique_%s_geohash_level UNIQUE (geohash, level);", table.PartitionTableName, table.PartitionTableName))
			db.Exec(fmt.Sprintf("CREATE INDEX idx_%s_bbox ON %s USING GIST(bbox);", table.PartitionTableName, table.PartitionTableName))
		} else {
			if err := db.Table(table.PartitionTableName).AutoMigrate(&TileSetPartition{}); err != nil {
				return err
			}
		}

		if errI := initTileSetPartitions(db, bound.MinLng, bound.MinLat,
			bound.MaxLng, bound.MaxLat, table.PartitionTableName, MinTileSetLevel); errI != nil {
			return errI
		}
	}

	return nil
}

func RemoveExpired(db *gorm.DB, expire time.Time, boundStr string) error {
	bound, err := parseProjectBound(boundStr)
	if err != nil {
		return err
	}
	for _, table := range AllTiles {
		if _, sourceErr := roadModelSources(table); sourceErr != nil {
			return sourceErr
		}
		if len(table.GeoTableNames) == 0 {
			continue
		}
		log.Infof("begin remove expired tileset table: %+v", table)

		if err := db.Table(table.PartitionTableName).
			Where("update_time < ? AND ST_Intersects(bbox, ST_MakeEnvelope(?, ?, ?, ?, 4326))",
				append([]interface{}{expire}, bound.args()...)...).
			Delete(&TileSetPartition{}).Error; err != nil {
			return err
		}

		log.Infof("finished expire remove tileset table: %+v", table)
	}

	return nil
}

func RefineUntilStable(db *gorm.DB, boundStr string, outputDirectory string) (resultErr error) {
	startedAt := time.Now()
	report := tilesetRefinementReport{
		Version:         1,
		Status:          "running",
		Bound:           boundStr,
		OutputDirectory: outputDirectory,
		StartedAt:       startedAt.Format(time.RFC3339Nano),
		Tables:          make([]refinementTableStats, 0, len(AllTiles)),
	}
	if outputDirectory == "" {
		return fmt.Errorf("tileset output directory is empty")
	}
	if err := os.MkdirAll(outputDirectory, 0755); err != nil {
		return fmt.Errorf("failed to create tileset output directory: %w", err)
	}
	defer func() {
		report.CompletedAt = time.Now().Format(time.RFC3339Nano)
		report.DurationMilliseconds = time.Since(startedAt).Milliseconds()
		if resultErr != nil {
			report.Status = "failed"
			report.Error = resultErr.Error()
		} else {
			report.Status = "success"
		}
		if err := writeTilesetRefinementReport(outputDirectory, report); err != nil {
			if resultErr == nil {
				resultErr = err
			} else {
				log.Errorf("failed to write tileset refinement report: %v", err)
			}
		}
	}()

	bound, err := parseProjectBound(boundStr)
	if err != nil {
		return err
	}
	for _, table := range AllTiles {
		var maxSourcePrecision = 0
		sources, sourceErr := roadModelSources(table)
		if sourceErr != nil {
			return sourceErr
		}
		for _, source := range sources {
			if source.Road.Precision > maxSourcePrecision {
				maxSourcePrecision = source.Road.Precision
			}
		}
		if maxSourcePrecision == 0 {
			maxSourcePrecision = int(MAX_GEOHASH_LEVEL)
		}
		if len(table.GeoTableNames) == 0 {
			continue
		}
		if err := ensureRoadSourceGeographyIndexes(db, sources); err != nil {
			return err
		}
		tableStartedAt := time.Now()
		tableStats := refinementTableStats{
			PartitionTable: table.PartitionTableName,
			SourceTables:   append([]string(nil), table.GeoTableNames...),
			Threshold:      table.Threshold,
			MaxLevel:       int16(maxSourcePrecision),
			Levels:         make([]refinementLevelStats, 0),
		}
		log.Infof("begin refine tileset table: %+v", table)
		tableStats.PartitionsBefore, err = countPartitionsInBound(db, table.PartitionTableName, nil, bound)
		if err != nil {
			return fmt.Errorf("failed to count partitions before refining %s: %w", table.PartitionTableName, err)
		}

		minLevel, err := GetMinLevelPartition(db, table.PartitionTableName, bound)
		if err != nil {
			return fmt.Errorf("failed to get min level: %v", err)
		}
		tableStats.MinLevel = minLevel
		var level = minLevel
		countUpdateStartedAt := time.Now()
		if errU := updateSourcePartitionCount(db, table, "", level, bound); errU != nil {
			return fmt.Errorf("failed to update partition count: %v", errU)
		}
		tableStats.InitialCountUpdateMilliseconds = time.Since(countUpdateStartedAt).Milliseconds()
		for {
			if level >= tableStats.MaxLevel {
				break
			}

			levelStats, errT := refinePartitionsWithStats(db, table, level, 10, bound)
			if errT != nil {
				return errT
			}
			tableStats.Levels = append(tableStats.Levels, levelStats)
			tableStats.PartitionsCreated += levelStats.ChildPartitionsCreated
			tableStats.PartitionsRemoved += levelStats.ChildPartitionsRemoved
			report.LevelsProcessed++

			level = level + 1
		}
		tableStats.PartitionsAfter, err = countPartitionsInBound(db, table.PartitionTableName, nil, bound)
		if err != nil {
			return fmt.Errorf("failed to count partitions after refining %s: %w", table.PartitionTableName, err)
		}
		tableStats.DurationMilliseconds = time.Since(tableStartedAt).Milliseconds()
		report.Tables = append(report.Tables, tableStats)
		report.TablesProcessed++
		report.PartitionsBefore += tableStats.PartitionsBefore
		report.PartitionsAfter += tableStats.PartitionsAfter
		report.PartitionsCreated += tableStats.PartitionsCreated
		report.PartitionsRemoved += tableStats.PartitionsRemoved

		log.Infof("finished refine tileset table: %+v", table)
	}

	return nil
}

func RefinePartitions(db *gorm.DB, table GeoTable, level int16, workerCount int, bound projectBound) error {
	sources, err := roadModelSources(table)
	if err != nil {
		return err
	}
	if err := ensureRoadSourceGeographyIndexes(db, sources); err != nil {
		return err
	}
	_, err = refinePartitionsWithStats(db, table, level, workerCount, bound)
	return err
}

func refinePartitionsWithStats(db *gorm.DB, table GeoTable, level int16, workerCount int, bound projectBound) (refinementLevelStats, error) {
	startedAt := time.Now()
	stats := refinementLevelStats{Level: level, ChildLevel: level + 1}
	childLevel := level + 1
	childCount, err := countPartitionsInBound(db, table.PartitionTableName, &childLevel, bound)
	if err != nil {
		return stats, fmt.Errorf("failed to count level %d partitions before refining: %w", childLevel, err)
	}
	stats.ChildPartitionsBefore = childCount

	// Step 1: fetch partitions in a short transaction (or even without tx if safe)
	var partitions []TileSetPartition
	err = db.Transaction(func(tx *gorm.DB) error {
		var err error
		partitions, err = GetNeedRefinePartitions(tx, table.PartitionTableName, level, bound)
		if err != nil {
			return fmt.Errorf("failed to get need refine partitions: %w", err)
		}

		roads, sourceErr := roadModelSources(table)
		if sourceErr != nil {
			return sourceErr
		}
		if len(partitions) == 0 && len(roads) == 0 {
			if errC := CleanupChildren(tx, table.PartitionTableName, "", level+1, bound); errC != nil {
				return fmt.Errorf("failed to cleanup empty children: %w", errC)
			}
		}
		return nil
	})
	if err != nil {
		return stats, err
	}
	stats.PartitionsToRefine = len(partitions)

	if len(partitions) == 0 {
		return finishRefinementLevelStats(db, table.PartitionTableName, bound, startedAt, stats)
	}

	// Step 2: process partitions in parallel, each with its own transaction
	g, _ := errgroup.WithContext(context.Background())
	g.SetLimit(workerCount)

	for _, p := range partitions {
		g.Go(func() error {
			return db.Transaction(func(tx *gorm.DB) error {
				if errC := CreateChildPartitions(tx, table.PartitionTableName, p, bound); errC != nil {
					return fmt.Errorf("partition %s: create child partitions failed: %w", p.Geohash, errC)
				}

				if errC := updateSourcePartitionCount(tx, table, p.Geohash, level+1, bound); errC != nil {
					return fmt.Errorf("partition %s: update partition count failed: %w", p.Geohash, errC)
				}

				if errC := cleanupSourceChildren(tx, table, p.Geohash, level+1, bound); errC != nil {
					return fmt.Errorf("partition %s: cleanup children failed: %w", p.Geohash, errC)
				}

				return nil
			})
		})
	}

	if err := g.Wait(); err != nil {
		return stats, err
	}
	return finishRefinementLevelStats(db, table.PartitionTableName, bound, startedAt, stats)
}

func finishRefinementLevelStats(db *gorm.DB, tableName string, bound projectBound, startedAt time.Time, stats refinementLevelStats) (refinementLevelStats, error) {
	childCount, err := countPartitionsInBound(db, tableName, &stats.ChildLevel, bound)
	if err != nil {
		return stats, fmt.Errorf("failed to count level %d partitions after refining: %w", stats.ChildLevel, err)
	}
	stats.ChildPartitionsAfter = childCount
	if childCount >= stats.ChildPartitionsBefore {
		stats.ChildPartitionsCreated = childCount - stats.ChildPartitionsBefore
	} else {
		stats.ChildPartitionsRemoved = stats.ChildPartitionsBefore - childCount
	}
	stats.DurationMilliseconds = time.Since(startedAt).Milliseconds()
	return stats, nil
}

func countPartitionsInBound(db *gorm.DB, tableName string, level *int16, bound projectBound) (int64, error) {
	var count int64
	query := db.Table(tableName).Where(
		"ST_Intersects(bbox, ST_MakeEnvelope(?, ?, ?, ?, 4326))", bound.args()...)
	if level != nil {
		query = query.Where("level = ?", *level)
	}
	if err := query.Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

func writeTilesetRefinementReport(outputDirectory string, report tilesetRefinementReport) error {
	content, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal tileset refinement report: %w", err)
	}
	reportPath := filepath.Join(outputDirectory, tilesetRefinementReportFilename)
	if err := os.WriteFile(reportPath, append(content, '\n'), 0644); err != nil {
		return fmt.Errorf("failed to write tileset refinement report %s: %w", reportPath, err)
	}
	log.Infof("tileset refinement report written to %s", reportPath)
	return nil
}

func CleanupChildren(db *gorm.DB, tableName string, parentHash string, level int16, bound projectBound) error {
	return db.Table(tableName).
		Where(fmt.Sprintf("parent_hash like '%s%%' AND level >= ? AND need_refine = false",
			parentHash)+" AND ST_Intersects(bbox, ST_MakeEnvelope(?, ?, ?, ?, 4326))",
			append([]interface{}{level}, bound.args()...)...).
		Delete(nil).Error
}

// GetNeedRefinePartitions 返回当前需要细分的分片
func GetNeedRefinePartitions(db *gorm.DB, tableName string, level int16, bound projectBound) ([]TileSetPartition, error) {
	var partitions []TileSetPartition

	err := db.Table(tableName).Where(
		"need_refine = ? AND level = ? AND ST_Intersects(bbox, ST_MakeEnvelope(?, ?, ?, ?, 4326))",
		append([]interface{}{true, level}, bound.args()...)...).
		Find(&partitions).Error
	if err != nil {
		return nil, err
	}
	return partitions, nil
}

// GetMinLevelPartition 获取 tileset_partition 表当前最小 level
func GetMinLevelPartition(db *gorm.DB, tableName string, bound projectBound) (int16, error) {
	var minLevel int16
	err := db.Table(tableName).
		Select("MIN(level)").
		Where("ST_Intersects(bbox, ST_MakeEnvelope(?, ?, ?, ?, 4326))", bound.args()...).
		Scan(&minLevel).Error
	if err != nil {
		return 0, err
	}
	return minLevel, nil
}

// geohashBase32 字符表
const geohashBase32 = "0123456789bcdefghjkmnpqrstuvwxyz"

// GenerateChildGeohashes 返回父 geohash 的所有 32 个子 geohash
func GenerateChildGeohashes(parent string) []string {
	children := make([]string, 0, 32)
	for _, c := range geohashBase32 {
		child := parent + string(c)
		children = append(children, child)
	}
	return children
}

// CreateChildPartitions 生成父分片的子分片
func CreateChildPartitions(db *gorm.DB, tableName string, parent TileSetPartition, bound projectBound) error {
	parentLevel := parent.Level
	childLevel := parentLevel + 1 // 下一层级

	// 获取父分片的子 geohash
	childGeohashes := GenerateChildGeohashes(parent.Geohash) // 返回 []string

	// 重置子分片计数
	if errC := db.Raw(fmt.Sprintf(`
			UPDATE %s
			SET total_count = 0, refined = false
			WHERE parent_hash = ?;
			`, tableName), parent.ParentHash).Error; errC != nil {
		return errC
	}

	var children []TileSetPartition
	for _, gh := range childGeohashes {
		if !geohashIntersectsBound(gh, bound) {
			continue
		}
		child := TileSetPartition{
			Geohash:    gh,
			Level:      childLevel,
			BBox:       geohashToBBoxWKT(gh),
			ParentHash: &parent.Geohash,
		}
		children = append(children, child)
	}

	// 批量插入子分片，忽略已存在的冲突
	if err := db.Clauses(
		clause.OnConflict{DoNothing: true},
	).
		Table(tableName).
		Create(&children).Error; err != nil {
		return err
	}

	// 更新父分片状态
	if err := db.Table(tableName).
		Where("id = ?", parent.ID).
		Updates(map[string]interface{}{
			"refined":     true,
			"need_refine": false,
		}).Error; err != nil {
		return err
	}

	return nil
}

// 检测是否需要分割
func CheckShouldSplit(db *gorm.DB, geoTables []string, parentHash string, level int16, threshold int, bound projectBound) bool {
	// Step1: 聚合 表
	// 合并统计结果
	countMap := make(map[string]map[string]int)
	sum := 0
	for _, table := range geoTables {
		// 统计 device 表
		var counts []GeoCount
		result := db.Raw(fmt.Sprintf(`
			SELECT ST_GeoHash(geom, ?) AS geohash,
				   COUNT(*) AS count
			FROM %s
			WHERE geom && ST_GeomFromGeoHash(?)
			  AND ST_GeoHash(geom, ?) LIKE ?
			  AND geom && ST_MakeEnvelope(?, ?, ?, ?, 4326)
			GROUP BY 1
		`, table),
			level,
			parentHash,
			level,
			parentHash+"%",
			bound.MinLng,
			bound.MinLat,
			bound.MaxLng,
			bound.MaxLat,
		).Scan(&counts)
		if result.Error != nil {
			return false
		}

		for _, d := range counts {
			if countMap[d.Geohash] == nil {
				countMap[d.Geohash] = make(map[string]int)
			}
			countMap[d.Geohash][table] = d.Count
			sum += d.Count
		}
	}

	nonEmpty := 0
	total := 0
	maxChild := 0

	// 控制总数
	if sum > MAX_TILE_MODEL_COUNT {
		return true
	}

	for _, tables := range countMap {
		count := 0
		for _, cnt := range tables {
			count = count + cnt
		}
		if count > 0 {
			nonEmpty++
			total += count
			if count > maxChild {
				maxChild = count
			}
		}
	}

	avg := 0
	if nonEmpty > 0 {
		avg = int(float64(total) / float64(nonEmpty))
	}

	// 关键判断条件
	should := nonEmpty >= 1 &&
		avg >= int(float64(threshold)*0.2) && // 平均密度不能太低
		maxChild >= int(float64(total)*0.2) // 有明显集中度
	return should
}

// 更新分片函数
func UpdatePartitionCount(db *gorm.DB, geoTables []string, tableName string, parentHash string, level int16, threshold int, bound projectBound) error {
	// Step1: 聚合 表
	// 合并统计结果
	countMap := make(map[string]map[string]int)
	for _, table := range geoTables {
		var counts []GeoCount
		hasColumnModel := db.Migrator().HasColumn(table, "model")
		if !hasColumnModel {
			// 统计表数据
			result := db.Raw(fmt.Sprintf(`
					SELECT ST_GeoHash(geom, ?) AS geohash,
						   COUNT(*) AS count
					FROM %s
					WHERE geom && ST_GeomFromGeoHash(?)
					  AND ST_GeoHash(geom, ?) LIKE ?
					  AND geom && ST_MakeEnvelope(?, ?, ?, ?, 4326)
					GROUP BY 1
				`, table),
				level,
				parentHash,
				level,
				parentHash+"%",
				bound.MinLng,
				bound.MinLat,
				bound.MaxLng,
				bound.MaxLat,
			).Scan(&counts)

			if result.Error != nil {
				return result.Error
			}
		} else {
			// 统计表数据
			result := db.Raw(fmt.Sprintf(`
					SELECT ST_GeoHash(geom, ?) AS geohash,
						   COUNT(*) AS count
					FROM %s
					WHERE geom && ST_GeomFromGeoHash(?)
					  AND ST_GeoHash(geom, ?) LIKE ?
					  AND geom && ST_MakeEnvelope(?, ?, ?, ?, 4326)
					  AND (model like '%%glb' or model like '%%gltf')
					GROUP BY 1
				`, table),
				level,
				parentHash,
				level,
				parentHash+"%",
				bound.MinLng,
				bound.MinLat,
				bound.MaxLng,
				bound.MaxLat,
			).Scan(&counts)

			if result.Error != nil {
				return result.Error
			}
		}

		for _, d := range counts {
			if countMap[d.Geohash] == nil {
				countMap[d.Geohash] = make(map[string]int)
			}
			countMap[d.Geohash][table] = d.Count
		}
	}

	if level > MinTileSetLevel {
		if !CheckShouldSplit(db, geoTables, parentHash, level, threshold, bound) {
			if errC := setTableGeohashNotRefine(db, tableName, parentHash); errC != nil {
				return errC
			}
			return nil
		}
	}

	// Step2: 遍历聚合结果，更新 tileset_partition
	for hash, tables := range countMap {
		count := 0
		for _, cnt := range tables {
			count = count + cnt
		}

		err2 := setTableGeohashRefine(db, tableName, level, hash, count)
		if err2 != nil {
			return err2
		}
	}

	return nil
}

func setTableGeohashNotRefine(db *gorm.DB, tableName string, hash string) error {
	// 更新父分片状态
	if err := db.Table(tableName).
		Where("geohash = ?", hash).
		Updates(map[string]interface{}{
			"refined":     false,
			"need_refine": false,
		}).Error; err != nil {
		return err
	}

	return nil
}

func setTableGeohashRefine(db *gorm.DB, tableName string, level int16, hash string, cnt int) error {

	parentHash := ""
	if len(hash) > 0 {
		parentHash = hash[:len(hash)-1]
	}
	bbox := geohashToBBoxWKT(hash)
	data := map[string]interface{}{
		"geohash":     hash,
		"level":       level,
		"total_count": cnt,
		"need_refine": true,
		"refined":     false,
		"parent_hash": parentHash,
		"bbox":        bbox,
		"update_time": time.Now(),
	}

	err := db.Table(tableName).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "geohash"}, {Name: "level"}}, // 冲突条件
		DoUpdates: clause.AssignmentColumns([]string{"total_count", "need_refine", "refined", "update_time"}),
	}).Create(data).Error

	if err != nil {
		return err
	}
	return nil
}
