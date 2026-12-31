package alert

// Config is what a master has to know for this. The zero value looks, and tells
// nobody.
type Config struct {
	Limits Limits
	Times  Times
	Ways   []Way
}

// Fill sets what isn't given.
func (c *Config) Fill() {
	c.Limits.defaults()
	c.Times.defaults()
}
