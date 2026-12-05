package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

// The environment Main reads.
const (
	// EnvAddr is where to listen; DefaultAddr when unset.
	EnvAddr = "JINGLES_ADAPTER_ADDR"
	// EnvConnection is the one connection this process serves; unset serves
	// any (tests, a built-in).
	EnvConnection = "JINGLES_ADAPTER_CONNECTION"
	// EnvTokenFile is the file holding the connection's bearer token, which
	// both directions carry.
	EnvTokenFile = "JINGLES_ADAPTER_TOKEN_FILE"
	// EnvSecretsDir holds the connection's mounted Secrets, as
	// <dir>/<connection>/<role>/<key>; unset means none.
	EnvSecretsDir = "JINGLES_ADAPTER_SECRETS_DIR"
	// EnvHostURL is the controller's host API; unset leaves Connection.Host nil.
	EnvHostURL = "JINGLES_HOST_URL"
)

// DefaultAddr is the adapter's port when EnvAddr is unset.
const DefaultAddr = ":8090"

// Main runs the adapter info describes until SIGTERM. With -self-check it
// prints info as /v1/info reports it, and exits 1 if that is not well formed,
// so a supervisor tries a new build before it serves.
func Main(info adapter.Info) {
	selfCheck := flag.Bool("self-check", false, "print the adapter's info as JSON and exit")
	flag.Parse()
	if *selfCheck {
		ri := rpc.InfoOf(info)
		_ = json.NewEncoder(os.Stdout).Encode(ri)
		if err := ri.Validate(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := run(info); err != nil {
		slog.Error("adapter", "adapter", info.Name, "err", err)
		os.Exit(1)
	}
}

func run(info adapter.Info) error {
	if err := rpc.InfoOf(info).Validate(); err != nil {
		return err
	}
	tokenFile := os.Getenv(EnvTokenFile)
	if tokenFile == "" {
		return fmt.Errorf("%s is not set", EnvTokenFile)
	}
	token, err := os.ReadFile(tokenFile)
	if err != nil {
		return err
	}
	c := Config{Info: info, Token: strings.TrimSpace(string(token)), Connection: os.Getenv(EnvConnection)}
	if c.Token == "" {
		return fmt.Errorf("%s is empty", tokenFile)
	}
	if u := os.Getenv(EnvHostURL); u != "" {
		c.Host = NewHost(u, c.Token, &http.Client{Timeout: 5 * time.Minute})
	}
	if dir := os.Getenv(EnvSecretsDir); dir != "" {
		c.Secrets = func(conn string) (map[string][]byte, error) { return ReadSecrets(dir, conn) }
	}
	addr := os.Getenv(EnvAddr)
	if addr == "" {
		addr = DefaultAddr
	}
	srv := &http.Server{Addr: addr, Handler: Handler(c), ReadHeaderTimeout: 10 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("adapter: serving", "adapter", info.Name, "addr", addr, "connection", c.Connection)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shut, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return srv.Shutdown(shut)
}

// ReadSecrets reads connection conn's Secrets from their mounts under dir, one
// directory per role (dir/conn/<role>), each a Secret with one key; none when
// dir/conn is not there.
func ReadSecrets(dir, conn string) (map[string][]byte, error) {
	out := map[string][]byte{}
	entries, err := os.ReadDir(filepath.Join(dir, conn))
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") || !e.IsDir() {
			continue
		}
		v, err := readSecret(filepath.Join(dir, conn, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("connection %s, secret %s: %w", conn, e.Name(), err)
		}
		if v != nil {
			out[e.Name()] = v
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
