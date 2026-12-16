package gateway

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
)

// The page cache and the temp store are set per connection, not per file. So
// the writer and every read connection of the pool must set them. Each of the
// pool's connections is checked, because the pool may hand a read to any one.
// The writer gets a 64 MB cache; each reader gets 8 MB, because the pool has
// several of them and each one would otherwise hold its own 64 MB.
func TestStoreConnectionsSetCacheSizeAndTempStore(t *testing.T) {
	t.Parallel()
	s, _ := newTestStore(t)
	r := s.db.Readers()
	if r == nil {
		t.Fatal("no read pool")
	}
	ctx := context.Background()

	w, err := s.db.Writer().Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	checkConnPragmas(t, "writer", w, -65536)

	var pool []*sql.Conn
	defer func() {
		for _, c := range pool {
			c.Close()
		}
	}()
	// Hold every pool connection at once, so each one is opened and asked.
	for i := 0; i < r.Stats().MaxOpenConnections; i++ {
		c, err := r.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		pool = append(pool, c)
	}
	for i, c := range pool {
		checkConnPragmas(t, fmt.Sprintf("read connection %d", i), c, -8192)
	}
}

// checkConnPragmas reads back the cache size and the temp store of one
// connection. A negative cache size is in KiB; temp_store 2 is MEMORY.
func checkConnPragmas(t testing.TB, name string, c *sql.Conn, wantCacheSize int) {
	t.Helper()
	ctx := context.Background()
	var cacheSize, tempStore int
	if err := c.QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&cacheSize); err != nil {
		t.Fatal(err)
	}
	if err := c.QueryRowContext(ctx, `PRAGMA temp_store`).Scan(&tempStore); err != nil {
		t.Fatal(err)
	}
	if cacheSize != wantCacheSize || tempStore != 2 {
		t.Fatalf("%s: cache_size %d, temp_store %d; want %d and 2 (MEMORY)", name, cacheSize, tempStore, wantCacheSize)
	}
}
