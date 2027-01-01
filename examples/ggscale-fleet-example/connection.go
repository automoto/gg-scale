package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/automoto/gg-scale/internal/fleet"
	fleetplugin "github.com/automoto/gg-scale/internal/fleet/plugin"
)

// The example serves project connections (plugin protocol version 2). A
// connection has two fields: the https address of the backend and its token.
// The example only checks that the token is set, and refuses a call without
// it; a real plugin builds a client from the values of each call and keeps no
// value on disk.
//
// Test helpers, read only by this example:
//   - GGSCALE_EXAMPLE_PROTOCOL=1 offers plugin protocol version 1 only.
//   - GGSCALE_EXAMPLE_CALL_LOG=<file> appends one JSON line for each call:
//     the call, the connection id and version, and whether a secret value of
//     the connection is in the environment or the arguments of the process.
//     It never writes a secret value.
//   - GGSCALE_EXAMPLE_OPTIONAL_FIELD=1 adds the optional secret field
//     region_key. (The host drops a variable whose name looks like a secret.)
//   - An api_url path /fail/<class> fails each call of the connection with
//     that class (see failClasses). /fail/echo fails with a text that holds
//     the token, as a plugin that leaks would: the host must not pass it on.

func (b *noopBackend) Fields() []fleet.ConnectionField {
	fields := []fleet.ConnectionField{
		{Key: "api_url", Label: "API URL", Help: "The https address of the backend.", Type: fleet.FieldURL, Required: true, LockedWhileActive: true},
		{Key: "token", Label: "Token", Help: "The token of the backend.", Type: fleet.FieldSecret, Required: true},
	}
	if b.optionalSecret {
		fields = append(fields, fleet.ConnectionField{Key: "region_key", Label: "Region key", Help: "An optional key of the backend region.", Type: fleet.FieldSecret})
	}
	return fields
}

func (b *noopBackend) TestConnection(_ context.Context, conn *fleet.Connection) (fleet.TestResult, error) {
	if err := b.call("test", conn); err != nil {
		return fleet.TestResult{}, err
	}
	return fleet.TestResult{Reachable: true, CredentialsOK: true}, nil
}

func (b *noopBackend) ForgetConnection(_ context.Context, id int64) error {
	b.record(callRecord{Call: "forget", ConnectionID: id})
	return nil
}

// failClasses are the classes that an api_url path /fail/<class> fails with.
var failClasses = map[string]error{
	"address_refused": fleet.ErrConnectionAddressRefused,
	"unreachable":     fleet.ErrConnectionUnreachable,
	"credentials":     fleet.ErrConnectionCredentials,
	"permissions":     fleet.ErrConnectionPermissions,
	"tls":             fleet.ErrConnectionTLS,
	"timeout":         fleet.ErrConnectionTimeout,
	"plugin":          fleet.ErrConnectionPlugin,
}

// callRecord is one line of the call log.
type callRecord struct {
	Call              string `json:"call"`
	ConnectionID      int64  `json:"connection_id,omitempty"`
	ConnectionVersion int64  `json:"connection_version,omitempty"`
	SecretInEnv       bool   `json:"secret_in_env,omitempty"`
}

// call records a call and returns the failure that the connection asks for.
func (b *noopBackend) call(name string, conn *fleet.Connection) error {
	if conn == nil {
		b.record(callRecord{Call: name})
		return nil
	}
	b.record(callRecord{Call: name, ConnectionID: conn.ID, ConnectionVersion: conn.Version, SecretInEnv: secretInProcess(conn.Secrets)})
	// A call without the token is refused. A plugin never serves a connection
	// with other credentials, for example those of the cluster it runs in.
	if conn.Secrets["token"] == "" {
		return fmt.Errorf("example: the connection has no token: %w", fleet.ErrConnectionCredentials)
	}
	return connectionFailure(conn)
}

func (b *noopBackend) record(r callRecord) {
	if b.callLog == "" {
		return
	}
	line, err := json.Marshal(r)
	if err != nil {
		return
	}
	b.logMu.Lock()
	defer b.logMu.Unlock()
	f, err := os.OpenFile(b.callLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) // #nosec G304 -- test helper path from the host
	if err != nil {
		fmt.Fprintln(os.Stderr, "example: call log:", err)
		return
	}
	defer f.Close() //nolint:errcheck // best effort test helper
	_, _ = f.Write(append(line, '\n'))
}

// secretInProcess reports whether a secret value is in the environment or the
// arguments of this process. The host must send credentials only inside the
// request.
func secretInProcess(secrets fleet.Secrets) bool {
	for _, v := range secrets {
		if v == "" {
			continue
		}
		for _, s := range append(os.Environ(), os.Args...) {
			if strings.Contains(s, v) {
				return true
			}
		}
	}
	return false
}

// connectionFailure returns the failure that the api_url path asks for, or
// nil.
func connectionFailure(conn *fleet.Connection) error {
	u, err := url.Parse(conn.Settings["api_url"])
	if err != nil {
		return nil
	}
	class, ok := strings.CutPrefix(u.Path, "/fail/")
	if !ok {
		return nil
	}
	if want, ok := failClasses[class]; ok {
		return fmt.Errorf("example: the backend at %s failed: %w", u.Host, want)
	}
	return fmt.Errorf("example: the backend refused the token %s", conn.Secrets["token"])
}

// protocolVersions returns the protocol versions to offer: version 1 only
// when GGSCALE_EXAMPLE_PROTOCOL is 1, else each version (nil).
func protocolVersions(getenv func(string) string) []int {
	if getenv("GGSCALE_EXAMPLE_PROTOCOL") == "1" {
		return []int{fleetplugin.ProtocolV1}
	}
	return nil
}
