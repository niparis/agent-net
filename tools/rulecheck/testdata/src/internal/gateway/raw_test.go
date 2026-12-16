package gateway

import (
	"database/sql"
	"testing"
)

// A test may run SQL to set up its fixtures, so the check skips this file.
func TestSetupSQL(t *testing.T) {
	var d *sql.DB
	_, _ = d.Query("SELECT 1")
}
