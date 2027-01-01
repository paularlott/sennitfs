package main

import (
	"context"
	"fmt"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/command"
)

var versionCommand = &cli.Command{
	Name: "version", Usage: "Show which version this is",
	Run: func(context.Context, *cli.Command) error {
		fmt.Println("sennit version", command.Number())
		return nil
	},
}
