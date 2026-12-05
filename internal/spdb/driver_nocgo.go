//go:build !cgo

package spdb

import (
	"database/sql"

	_ "modernc.org/sqlite"
)

// DriverName is the database/sql driver selected by this build.
const DriverName = "sqlite"

// Open opens a SQLite database using pure-Go modernc.org/sqlite when cgo is
// disabled.
func Open(dsn string) (*sql.DB, error) {
	return sql.Open(DriverName, dsn)
}
