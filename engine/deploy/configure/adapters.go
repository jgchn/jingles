package main

import (
	"context"
	"errors"
	"maps"
	"slices"

	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/adapter/all"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
	"github.com/jgchn/jingles/engine/internal/config"
)

// checkAdapters checks cfg's connections and grants as the controller will,
// with every adapter linked into this binary, each run as its pod runs it
// (loopback), and returns the checked config and the registry agent
// files are checked against, whose adapters keep running until done is
// called.
func checkAdapters(ctx context.Context, cfg *config.Config) (_ *config.Config, _ *engadapter.Registry, done func(), _ error) {
	local := &loopback.Adapters{Infos: all.Infos}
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
