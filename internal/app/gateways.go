package app

import (
	"log/slog"
	"net/http"

	"github.com/paularlott/sennit/internal/client"
)

func gateways(c *Config, log *slog.Logger, gateway func(string, func()) *client.Client,
	serve func(what, listen, cert, key string, h http.Handler) error, closers *[]func()) error {
	return nil
}
