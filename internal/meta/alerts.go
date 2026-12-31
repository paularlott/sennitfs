package meta

// How bad an alert is.
const (
	AlertBad  = "bad"
	AlertWarn = "warn"
)

// Alert is something that is wrong, as the active master keeps track of it: see
// package alert.
type Alert struct {
	Key   string // the same for as long as it is about the same thing
	Kind  string // one of a few: see docs/monitoring.md
	Level string
	Text  string
	Since int64 // when it was found first, Unix ns
	// Raised is when it had lasted long enough to be told of, 0 before that.
	Raised int64 `msgpack:",omitempty"`
	// Ending says that it isn't so any more, but only since a moment ago.
	Ending bool `msgpack:",omitempty"`
}

// Named is a kind of alert about one thing, like a chunk server.
func Named(kind, name string) string { return kind + "/" + name }
