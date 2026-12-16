package main

import (
	"testing"

	"golang.org/x/tools/go/analysis/analysistest"
)

func TestRawSQLFlagsOutsideTheOwners(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), RawSQLAnalyzer, "internal/gateway")
}

// The owners run SQL themselves: internal/db and its domains, internal/daemon
// and its packages, and internal/sqlitecache. The analyzer must report nothing
// in them.
func TestRawSQLAllowsTheOwners(t *testing.T) {
	analysistest.Run(t, analysistest.TestData(), RawSQLAnalyzer,
		"internal/db", "internal/db/apps", "internal/daemon/claude", "internal/sqlitecache")
}
