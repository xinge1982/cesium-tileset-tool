package traffic_feature

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"unicode/utf8"

	"cesium-tileset-tool/config"
	"cesium-tileset-tool/map3d/road"
	"gorm.io/gorm"
)

type roadIndex struct {
	name       string
	definition string
	cursor     string
}

// Prepare indexes before refinement and before the exporter starts paged reads.
func ensureRoadBuildIndexes(db *gorm.DB, table GeoTable, sources []config.TilesetSourceConfig) error {
	if len(sources) == 0 {
		return nil
	}
	_, partition, qualified := strings.Cut(table.PartitionTableName, ".")
	if !qualified {
		partition = table.PartitionTableName
	}
	relation := quotePartitionRelation(table.PartitionTableName)
	for _, index := range []roadIndex{
		{name: roadIndexName(partition, "_bbox"), definition: `USING gist ("bbox")`},
		{name: roadIndexName(partition, "_level_parent_hash"), definition: `USING btree ("level", "parent_hash")`},
	} {
		if err := ensureRoadIndex(db, relation, index); err != nil {
			return err
		}
	}

	checked := make(map[[2]string]bool)
	for _, source := range sources {
		tables := []config.TableConfig{source.Table}
		if source.Road.CenterlineTable != nil {
			tables = append(tables, *source.Road.CenterlineTable)
		}
		if source.Road.Marking.SurfaceTable != nil &&
			(source.Road.BuildType == string(road.BuildTypeRoadMarking) || source.Road.BuildType == string(road.BuildTypeRoadMarkSurface)) {
			tables = append(tables, *source.Road.Marking.SurfaceTable)
		}
		for i, sourceTable := range tables {
			relation, geometry, key, err := roadSourceRelation(sourceTable)
			if err != nil {
				return err
			}
			_, name, qualified := strings.Cut(sourceTable.Name, ".")
			if !qualified {
				name = sourceTable.Name
			}
			transformed := fmt.Sprintf("ST_Transform(%s, 4326)", quoteIdentifier(geometry))
			indexes := []roadIndex{
				{name: roadIndexName(name, "_"+geometry+"_4326_gist"), definition: "USING gist ((" + transformed + "))"},
				{name: roadIndexName(name, "_"+key+"_cursor"), definition: "USING btree (" + quoteIdentifier(key) + ")", cursor: key},
			}
			if i == 0 && (source.Road.BuildType == string(road.BuildTypeRoadSideWall) || source.Road.BuildType == string(road.BuildTypeRoadMarking)) {
				indexes = append(indexes, roadIndex{
					name: roadGeographyIndexName(name), definition: "USING gist ((" + transformed + "::geography))",
				})
			}
			for _, index := range indexes {
				identity := [2]string{relation, index.name}
				if checked[identity] {
					continue
				}
				if err := ensureRoadIndex(db, relation, index); err != nil {
					return err
				}
				checked[identity] = true
			}
		}
	}
	return nil
}

func ensureRoadIndex(db *gorm.DB, relation string, index roadIndex) error {
	err := db.Transaction(func(tx *gorm.DB) error {
		// Serialize checks for the same relation, including schema aliases.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(to_regclass(?)::oid::text || ':road_geog_4326', 0))`, relation).Error; err != nil {
			return err
		}
		if index.cursor != "" {
			var exists bool
			err := tx.Raw(`SELECT EXISTS (
    SELECT 1
    FROM pg_catalog.pg_index i
    JOIN pg_catalog.pg_class c ON c.oid = i.indexrelid
    JOIN pg_catalog.pg_am am ON am.oid = c.relam
    JOIN pg_catalog.pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = i.indkey[0]
    WHERE i.indrelid = to_regclass(?) AND a.attname = ? AND am.amname = 'btree'
      AND i.indisvalid AND i.indisready AND i.indpred IS NULL
)`, relation, index.cursor).Scan(&exists).Error
			if err != nil || exists {
				return err
			}
		}
		var existing struct{ Valid bool }
		result := tx.Raw(`SELECT (i.indisvalid AND i.indisready) AS valid
FROM pg_catalog.pg_index i
JOIN pg_catalog.pg_class c ON c.oid = i.indexrelid
WHERE i.indrelid = to_regclass(?) AND c.relname = ?`, relation, index.name).Scan(&existing)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected > 0 {
			if !existing.Valid {
				return fmt.Errorf("existing index is invalid; rebuild it before refining")
			}
			return nil
		}
		if err := tx.Exec("SET LOCAL statement_timeout = 0").Error; err != nil {
			return err
		}
		return tx.Exec(fmt.Sprintf("CREATE INDEX %s ON %s %s", quoteIdentifier(index.name), relation, index.definition)).Error
	})
	if err != nil {
		return fmt.Errorf("ensure road index %s on %s: %w", index.name, relation, err)
	}
	return nil
}

func roadGeographyIndexName(tableName string) string {
	return roadIndexName(tableName, "_geog_4326_gist")
}

func roadIndexName(tableName, suffix string) string {
	name := "idx_" + tableName + suffix
	const maxIdentifierBytes = 63
	if len(name) <= maxIdentifierBytes {
		return name
	}
	hash := sha256.Sum256([]byte(name))
	// Keep the tail of verbose suffixes within PostgreSQL's byte limit.
	for len(suffix) > 24 {
		_, size := utf8.DecodeLastRuneInString(suffix)
		suffix = suffix[:len(suffix)-size]
	}
	tail := fmt.Sprintf("_%x%s", hash[:4], suffix)
	prefix := "idx_" + tableName
	for len(prefix)+len(tail) > maxIdentifierBytes {
		_, size := utf8.DecodeLastRuneInString(prefix)
		prefix = prefix[:len(prefix)-size]
	}
	return prefix + tail
}
