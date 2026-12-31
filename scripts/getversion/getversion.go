// Command getversion prints the version, for the Taskfile.
package main

import (
	"fmt"

	"github.com/paularlott/sennitfs/internal/version"
)

func main() { fmt.Println(version.Version) }
