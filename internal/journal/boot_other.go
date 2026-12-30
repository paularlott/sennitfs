//go:build !darwin

package journal

func bootTime() string { return "" }
