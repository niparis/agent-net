package gateway

// seedLegacyMaturity writes a maturity row the way an older gateway stored it.
// Shipped rows stay in the database (B5), but nothing reads them any more.
func (s *Store) seedLegacyMaturity(node, value string) error {
	_, err := s.db.Exec(`INSERT INTO charter_values VALUES('repo',?,'maturity',?,?,'owner') ON CONFLICT(level,scope,attr) DO UPDATE SET value=excluded.value`, node, value, s.now().UnixNano())
	return err
}
