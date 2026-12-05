package host

import (
	"bytes"
	"crypto/subtle"
	"os"
	"path/filepath"
)

// TokenFile is the key of a connection's adapter token Secret.
const TokenFile = "token"

// Tokens tells which connection an adapter's bearer token is, from each
// connection's token as mounted: <Dir>/<connection>/token. It reads them on
// each call, so a connection config.yaml adds can call once its Secret is
// mounted, and a rotated token works without a restart.
type Tokens struct {
	Dir string
	// Connections are those that may call: config.yaml's and the built-ins
	// (config.Config.Origins).
	Connections func() []string
}

// Lookup is the connection whose token is token; one without a token mounted
// matches none.
func (t Tokens) Lookup(token string) (string, bool) {
	if token == "" {
		return "", false
	}
	for _, conn := range t.Connections() {
		b, err := os.ReadFile(filepath.Join(t.Dir, conn, TokenFile))
		if err != nil {
			continue
		}
		if want := bytes.TrimSpace(b); len(want) > 0 && subtle.ConstantTimeCompare(want, []byte(token)) == 1 {
			return conn, true
		}
	}
	return "", false
}
