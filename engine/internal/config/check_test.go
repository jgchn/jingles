package config

import (
	"context"
	"errors"
	"testing"

	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
)

// checked is c checked by its adapters as the controller checks it, the
// compiled-in ones run through serve (engadapter.Local).
func checked(t *testing.T, c *Config) *Config {
	t.Helper()
	local := &engadapter.Local{}
	t.Cleanup(local.Close)
	conns := &engadapter.Connections{Registry: &engadapter.Registry{}, Client: local.Client, Adapters: c.Adapters}
	conns.Discover(context.Background())
	return c.Checked(context.Background(), conns)
}

// checkErr joins what Checked found wrong: each connection off and each agent
// dropped.
func (c *Config) checkErr() error {
	var errs []error
	for _, conn := range c.Origins() {
		if err := c.checks.off[conn]; err != nil {
			errs = append(errs, err)
		}
	}
	for _, agent := range sortedKeys(c.checks.dropped) {
		errs = append(errs, c.checks.dropped[agent])
	}
	return errors.Join(errs...)
}

// parseChecked is Parse, then Checked: its error is either's, so a test sees
// every problem config.yaml has, as the controller would report it.
func parseChecked(t *testing.T, b []byte) (*Config, error) {
	t.Helper()
	cfg, err := Parse(b)
	if err != nil {
		return nil, err
	}
	cfg = checked(t, cfg)
	return cfg, cfg.checkErr()
}
