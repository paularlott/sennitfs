//go:build race

package chunkstore

// Badger v4.9.6 reads the memtable's maxVersion without a lock when garbage
// collection starts (db.go, MaxVersion). Finding an older version there only
// makes it keep more, so it does no harm, but the race detector would fail
// every test that writes during Reclaim. Under it, each step has the store to
// itself.
const raceDetector = true
