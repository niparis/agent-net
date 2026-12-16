package gateway

import (
	storedb "github.com/niparis/agent-net/internal/db"
	"github.com/niparis/agent-net/internal/db/dbtest"
)

// The engine's names, as the store tests use them.
const (
	baselineSchemaVersion = storedb.BaselineVersion
	walCheckpointPages    = storedb.CheckpointPages
)

var (
	migrations    = storedb.Migrations()
	schemaListing = dbtest.SchemaListing
	firstDiff     = dbtest.FirstDiff
)
