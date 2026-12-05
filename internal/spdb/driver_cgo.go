//go:build cgo

package spdb

import (
	"database/sql"

	_ "github.com/mattn/go-sqlite3"
)

// DriverName is the database/sql driver selected by this build.
const DriverName = "sqlite3"

// Open opens a SQLite database using mattn/go-sqlite3 when cgo is enabled.
// Any modernc-style _pragma=key(val) query parameters are translated into
// mattn/go-sqlite3 _key=val parameters.
func Open(dsn string) (*sql.DB, error) {
	return sql.Open(DriverName, translatePragmaDSN(dsn))
}
