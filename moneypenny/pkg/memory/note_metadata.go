package memory

import (
	"database/sql"
	"fmt"
)

func migrateNoteMetadata(db *sql.DB) error {
	var columns int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info('memory_nodes') WHERE name IN ('created_at','updated_at','review_after')`).Scan(&columns); err != nil || columns == 3 {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, field := range []struct{ name, definition string }{
		{"created_at", "TEXT NOT NULL DEFAULT ''"}, {"updated_at", "TEXT NOT NULL DEFAULT ''"}, {"review_after", "TEXT"},
	} {
		var exists int
		if err := tx.QueryRow(`SELECT count(*) FROM pragma_table_info('memory_nodes') WHERE name=?`, field.name).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			if _, err := tx.Exec("ALTER TABLE memory_nodes ADD COLUMN " + field.name + " " + field.definition); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

func normalizeNoteMetadata(meta *NoteMetadata) error {
	if meta.ReviewAfter == nil {
		return nil
	}
	value, err := normalizeTimestamp(*meta.ReviewAfter)
	if err != nil {
		return fmt.Errorf("review_after: %w", err)
	}
	meta.ReviewAfter = &value
	return nil
}
