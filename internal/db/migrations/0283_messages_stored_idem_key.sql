-- Partial index for StoredByKeyPrefix (dispatchOwnerItems) so empty checks
-- seek the index instead of scanning stored message bodies.
CREATE INDEX messages_stored_idem_key ON messages (idem_key) WHERE state = 'stored';
