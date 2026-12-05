package main

// Until the adapters leave this binary, the controller runs the compiled-in
// ones itself (engadapter.Local), each connection's on a loopback listener
// through serve, and reaches them over the same RPC as an adapter pod. It
// reads their secrets from the controller's own mounts, as the adapter pod
// will from its own.

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/remote"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	_ "github.com/jgchn/jingles/engine/internal/adapter/all" // registers the compiled-in adapters
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/host"
)

// EnvAdapters set to AdaptersRemote reaches every connection's adapter at
// cluster.adapter_url; otherwise the compiled-in adapters run in this process.
const (
	EnvAdapters    = "JINGLES_ADAPTERS"
	AdaptersRemote = "remote"
)

// localAdapters runs the compiled-in adapters with the controller's Hosts and
// secrets; calls are the controller's, which its Hosts' Ledgers reach.
func localAdapters(cfg func() *config.Config, hosts *host.Hosts, calls *remote.Calls) *engadapter.Local {
	return &engadapter.Local{
		Host: func(conn string) adapter.Host { return hosts.For(conn) },
		Secrets: func(conn string) (map[string][]byte, error) {
			return connectionSecrets(config.ConnectionSecretsDir, cfg(), conn)
		},
		Calls: calls,
	}
}

// connectionSecrets reads connection name's Secrets from their mounts under dir,
// one directory per role holding the Secret's one key.
func connectionSecrets(dir string, cfg *config.Config, name string) (map[string][]byte, error) {
	out := map[string][]byte{}
	var roles []string
	if cn := cfg.Connections[name]; cn != nil {
		roles = slices.Sorted(maps.Keys(cn.Secrets))
	}
	for _, role := range roles {
		v, err := readSecret(filepath.Join(dir, name, role))
		if err != nil {
			return nil, fmt.Errorf("connection %s, secret %s: %w", name, role, err)
		}
		if v != nil {
			out[role] = v
		}
	}
	return out, nil
}

// readSecret is the one key of a mounted Secret, nil when it is not mounted.
// Kubernetes adds dot entries (..data) beside the keys, which are skipped.
func readSecret(dir string) ([]byte, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".") {
			keys = append(keys, e.Name())
		}
	}
	if len(keys) != 1 {
		return nil, fmt.Errorf("want one key in %s, found %d", dir, len(keys))
	}
	v, err := os.ReadFile(filepath.Join(dir, keys[0]))
	return bytes.TrimSpace(v), err
}
