//go:build !linux

package main

const evictNote = "not cold, as nothing here drops the page cache."

func evict(string) {}
