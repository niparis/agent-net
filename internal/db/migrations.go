package db

import (
	"embed"
	"strings"
)

// BaselineVersion is the schema version that schema.sql and seed.sql make. The
// baseline was squashed twice: migrations 1 to 261 in v0.6 (decision 0202),
// then 262 to 280 in the release after v0.6.81 (decision 0232).
const BaselineVersion = 280

// baselineRelease is the last release that can upgrade a file older than the
// baseline. The error that refuses such a file names it.
const baselineRelease = "v0.6.81"

// An empty file gets baselineSchema and then baselineSeed.
var (
	//go:embed schema.sql
	baselineSchema string
	//go:embed seed.sql
	baselineSeed string
)

// Each file of migrations/ is one step, applied in name order after the
// baseline: 0281_name.sql makes version 281. A step that has shipped is never
// edited, renamed or removed; testdata/migrations.lock holds the hash of its
// text without the final newline, after the 280 lines of the squashed history.
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

// Migrations returns the text of each step after the baseline, in order.
func Migrations() []string {
	// The embed directive above makes both reads certain to work, and ReadDir
	// sorts by name.
	entries, err := migrationFiles.ReadDir("migrations")
	if err != nil {
		panic(err)
	}
	steps := make([]string, len(entries))
	for i, e := range entries {
		raw, err := migrationFiles.ReadFile("migrations/" + e.Name())
		if err != nil {
			panic(err)
		}
		steps[i] = strings.TrimSuffix(string(raw), "\n")
	}
	return steps
}

// Baseline is the SQL that makes an empty file a store at BaselineVersion. A
// package test that needs the gateway's tables without the engine runs it.
func Baseline() string { return baselineSchema + baselineSeed }
