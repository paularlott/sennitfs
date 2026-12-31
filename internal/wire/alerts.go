package wire

// AlertBook is what a master knows of alerts and who was told, as package alert
// has it. With none, the other's is asked for. The answer says too which version
// answers, and its time in Unix ns. /master/alerts -> AlertBook
type AlertBook struct {
	Book    []byte
	Version string
	Now     int64
}

// AlertTested is how sending a test message from one master went.
// /master/alert-test -> AlertTested
type (
	AlertTested struct {
		Master string
		Ways   []AlertWay // none if it isn't set up to tell anybody
	}
	AlertWay struct{ Name, Error string }
)
