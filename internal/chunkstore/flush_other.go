//go:build !linux

package chunkstore

import "os"

func flush(f *os.File) error { return f.Sync() }

func startWriting(*os.File, int64, int64) {}
