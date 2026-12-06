package main

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapters/github/wire"
	"github.com/jgchn/jingles/adapters/jingles/jingles"
	"github.com/jgchn/jingles/adapters/schedule/schedule"
	"github.com/jgchn/jingles/adapters/slack/slack"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
	"github.com/jgchn/jingles/engine/internal/config"
)

// adapters are every adapter in adapters/, which configure links to check
// config.yaml client side; the controller links none: it hears each one's
// Info from its pod. A new adapter is added here.
var adapters = []adapter.Info{wire.Info, jingles.Info, schedule.Info, slack.Info}

// toolPackages are the packages of adapter name's run-pod tools.
func toolPackages(name string) []string {
	var pkgs []string
	for _, info := range adapters {
		if info.Name == name {
			for _, t := range info.Tools {
				pkgs = append(pkgs, t.Package)
			}
		}
	}
	return pkgs
}

// checkAdapters checks cfg's connections and grants as the controller will,
// with every adapter linked into this binary, each run as its pod runs it
// (loopback), and returns the checked config and the registry agent
// files are checked against, whose adapters keep running until done is
// called.
func checkAdapters(ctx context.Context, cfg *config.Config) (_ *config.Config, _ *engadapter.Registry, done func(), _ error) {
	local := &loopback.Adapters{Infos: adapters}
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
	if err := checked.AlertsErr(); err != nil {
		errs = append(errs, err)
	}
	return checked, reg, local.Close, errors.Join(errs...)
}
