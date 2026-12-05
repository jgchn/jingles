package main

import (
	"context"
	"errors"
	"maps"
	"slices"

	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	_ "github.com/jgchn/jingles/engine/internal/adapter/all" // registers the compiled-in adapters
	"github.com/jgchn/jingles/engine/internal/config"
)

// checkAdapters checks cfg's connections and grants as the controller will,
// with the adapters compiled into this binary run as the controller runs them
// (engadapter.Local), and returns the checked config and the registry agent
// files are checked against, whose adapters keep running until done is
// called.
func checkAdapters(ctx context.Context, cfg *config.Config) (_ *config.Config, _ *engadapter.Registry, done func(), _ error) {
	local := &engadapter.Local{}
	reg := &engadapter.Registry{}
	conns := &engadapter.Connections{Registry: reg, Adapters: cfg.Adapters, Client: local.Client}
	conns.Discover(ctx)
	checked := cfg.Checked(ctx, conns)
	var errs []error
	for _, conn := range checked.Origins() {
		if err := checked.Off(conn); err != nil {
			errs = append(errs, err)
		}
	}
	for _, agent := range slices.Sorted(maps.Keys(cfg.Agents)) {
		if err := checked.Dropped(agent); err != nil {
			errs = append(errs, err)
		}
	}
	return checked, reg, local.Close, errors.Join(errs...)
}
