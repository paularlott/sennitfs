// Command getversion prints the version, for the Taskfile.
package main

import (
	"fmt"

	"github.com/paularlott/sennit/internal/version"
)

func main() { fmt.Println(version.Version) }
