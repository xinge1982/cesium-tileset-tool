package traffic_feature

import (
	"crypto/sha256"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"cesium-tileset-tool/config"
	"cesium-tileset-tool/map3d/road"
	"gorm.io/gorm"
)

// Count crossing surfaces and lines in every intersected partition, never by centroid.
func roadPartitionCountQuery(table GeoTable, source config.TilesetSourceConfig, parentHash string, level int16, bound projectBound) (string, []any, error) {
	name, geometry, _, err := roadSourceRelation(source.Table)
	if err != nil {
		return "", nil, err
	}
	filter, filterArgs, err := roadSourceFilter(source.Road)
	if err != nil {
		return "", nil, err
	}
	spatial := fmt.Sprintf("ST_Intersects(ST_Transform(t.%s,4326), p.bbox)", quoteIdentifier(geometry))
	args := []any{}
	if source.Road != nil && source.Road.BuildType == "barrier_wave" {
		// Count cells reached by the swept board/support offset as well as the input line.
		// Otherwise deep cells adjacent to a centerline could be deleted as empty.
		diameter, offset := float64(source.Road.Posts.Diameter), float64(source.Road.Posts.LateralOffset)
		if diameter == 0 {
			diameter = .114
		}
		if offset == 0 {
			offset = .230
		}
		sweepPadding, err := road.BarrierSweepPadding(barrierSubtypeOptions(source.Road))
		if err != nil {
			return "", nil, err
		}
		padding := math.Max(sweepPadding, math.Max(.5, offset+diameter/2+.1))
		spatial = fmt.Sprintf("ST_DWithin(ST_Transform(t.%s,4326)::geography, p.bbox::geography, ?)", quoteIdentifier(geometry))
		args = append(args, padding)
	}
	if source.Road != nil && source.Road.BuildType == string(road.BuildTypeRoadMarking) {
		// Line joins can extend four half-widths beyond their source line.
		marking := roadMarkingOptionsFromConfig(source.Road.Marking)
		widthFields := marking.WidthFields()
		widths := make([]string, 0, len(widthFields)+1)
		for _, field := range widthFields {
			widths = append(widths, `(SELECT CASE WHEN raw ~ ? THEN NULLIF(GREATEST(raw::double precision, 0), 0) END FROM (SELECT btrim(to_jsonb(t)->>CAST(? AS text)) AS raw) AS width_field)`)
			args = append(args, `^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`, field)
		}
		fallback := marking.Width
		if fallback == 0 {
			fallback = road.DefaultRoadMarkingWidth
		}
		widths = append(widths, "?")
		args = append(args, float64(fallback))
		spatial = fmt.Sprintf("ST_DWithin(ST_Transform(t.%s,4326)::geography, p.bbox::geography, 2 * COALESCE(%s))",
			quoteIdentifier(geometry), strings.Join(widths, ", "))
	}
	query := fmt.Sprintf(`SELECT p.geohash, COUNT(*) AS count FROM %s AS p JOIN %s AS t
        ON %s
        WHERE p.level = ? AND ST_Intersects(p.bbox, ST_MakeEnvelope(?, ?, ?, ?,4326))`, quotePartitionRelation(table.PartitionTableName), name, spatial)
	query += fmt.Sprintf(" AND ST_Intersects(ST_Transform(t.%s,4326), ST_MakeEnvelope(?, ?, ?, ?,4326))", quoteIdentifier(geometry))
	args = append(args, level, bound.MinLng, bound.MinLat, bound.MaxLng, bound.MaxLat, bound.MinLng, bound.MinLat, bound.MaxLng, bound.MaxLat)
	if parentHash != "" {
		query += " AND p.parent_hash = ?"
		args = append(args, parentHash)
	}
	query += filter + " GROUP BY p.geohash"
	return query, append(args, filterArgs...), nil
}

// Handle a schema-qualified partition table without interpreting SQL fragments.
func quotePartitionRelation(name string) string {
	// Table identifiers are supplied by the same trusted configuration as the old path.
	parts := strings.Split(name, ".")
	for i := range parts {
		parts[i] = quoteIdentifier(parts[i])
	}
	return strings.Join(parts, ".")
}

// Install source indexes before refinement workers start their transactions.
func ensureRoadSourceGeographyIndexes(db *gorm.DB, sources []config.TilesetSourceConfig) error {
	for _, source := range sources {
		relation, geometry, _, err := roadSourceRelation(source.Table)
		if err != nil {
			return err
		}
		_, tableName, qualified := strings.Cut(source.Table.Name, ".")
		if !qualified {
			tableName = source.Table.Name
		}
		indexName := roadGeographyIndexName(tableName)
		err = db.Transaction(func(tx *gorm.DB) error {
			// Serialize builds of the same source across jobs, including schema aliases.
			if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(to_regclass(?)::oid::text || ':road_geog_4326', 0))`, relation).Error; err != nil {
				return err
			}
			var index struct{ Valid bool }
			result := tx.Raw(`SELECT i.indisvalid AS valid
FROM pg_catalog.pg_index i
JOIN pg_catalog.pg_class c ON c.oid = i.indexrelid
WHERE i.indrelid = to_regclass(?) AND c.relname = ?`, relation, indexName).Scan(&index)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected > 0 {
				if !index.Valid {
					return fmt.Errorf("existing index is invalid; rebuild it before refining")
				}
				return nil
			}
			// The connection's query timeout can be too short for the initial index build.
			if err := tx.Exec("SET LOCAL statement_timeout = 0").Error; err != nil {
				return err
			}
			return tx.Exec(fmt.Sprintf("CREATE INDEX %s ON %s USING gist ((ST_Transform(%s, 4326)::geography))",
				quoteIdentifier(indexName), relation, quoteIdentifier(geometry))).Error
		})
		if err != nil {
			return fmt.Errorf("ensure geography index %s on %s: %w", indexName, relation, err)
		}
	}
	return nil
}

func roadGeographyIndexName(tableName string) string {
	name := "idx_" + tableName + "_geog_4326_gist"
	const maxIdentifierBytes = 63
	if len(name) <= maxIdentifierBytes {
		return name
	}
	hash := sha256.Sum256([]byte(name))
	suffix := fmt.Sprintf("_%x_geog_4326_gist", hash[:4])
	prefix := "idx_" + tableName
	for len(prefix)+len(suffix) > maxIdentifierBytes {
		_, size := utf8.DecodeLastRuneInString(prefix)
		prefix = prefix[:len(prefix)-size]
	}
	return prefix + suffix
}

// Preserve legacy point-model statistics and dispatch road-only tables separately.
func updateSourcePartitionCount(db *gorm.DB, table GeoTable, parentHash string, level int16, bound projectBound) error {
	sources, err := roadModelSources(table)
	if err != nil {
		return err
	}
	if len(sources) == 0 {
		return UpdatePartitionCount(db, table.GeoTableNames, table.PartitionTableName, parentHash, level, table.Threshold, bound)
	}
	if table.Threshold <= 0 {
		return fmt.Errorf("road partition threshold must be positive")
	}
	counts := map[string]int{}
	for _, source := range sources {
		query, args, err := roadPartitionCountQuery(table, source, parentHash, level, bound)
		if err != nil {
			return err
		}
		var rows []GeoCount
		if err = db.Raw(query, args...).Scan(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			counts[row.Geohash] += row.Count
		}
	}
	return db.Transaction(func(tx *gorm.DB) error {
		var partitions []TileSetPartition
		query := tx.Table(table.PartitionTableName).Where("level = ? AND ST_Intersects(bbox, ST_MakeEnvelope(?, ?, ?, ?,4326))", append([]any{level}, bound.args()...)...)
		if parentHash != "" {
			query = query.Where("parent_hash = ?", parentHash)
		}
		if err = query.Find(&partitions).Error; err != nil {
			return err
		}
		for _, partition := range partitions {
			count := counts[partition.Geohash]
			refine := count > table.Threshold && level < MAX_GEOHASH_LEVEL
			if err = tx.Table(table.PartitionTableName).Where("id = ?", partition.ID).Updates(map[string]any{
				"total_count": count, "need_refine": refine, "refined": false, "update_time": time.Now(),
			}).Error; err != nil {
				return err
			}
			if !refine {
				// A previous run may have refined this cell; make it a real leaf again.
				// Also remove empty descendants after source deletions or filter changes.
				if err = tx.Table(table.PartitionTableName).Where("geohash LIKE ? AND level > ?", partition.Geohash+"%", level).Delete(&TileSetPartition{}).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Keep nonempty road leaves even when they no longer need further subdivision.
func cleanupSourceChildren(db *gorm.DB, table GeoTable, parentHash string, level int16, bound projectBound) error {
	sources, err := roadModelSources(table)
	if err != nil {
		return err
	}
	if len(sources) == 0 {
		return CleanupChildren(db, table.PartitionTableName, parentHash, level, bound)
	}
	return db.Table(table.PartitionTableName).Where("parent_hash = ? AND level = ? AND total_count = 0", parentHash, level).Delete(&TileSetPartition{}).Error
}
