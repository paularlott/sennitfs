//go:build !linux

package client

import "os"

func removed(*os.File) bool { return false }
