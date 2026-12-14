package config

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"

	env "github.com/caarlos0/env/v11"
)

// fieldMeta describes one env-backed Config field, derived from struct tags.
type fieldMeta struct {
	fieldName    string
	envName      string
	fileFallback bool
}

// fieldMetas reflects over Config and returns the env metadata for every field
// that maps to an env var. It backs Load's error renaming.
func fieldMetas() []fieldMeta {
	return fieldMetasOf(reflect.TypeOf(Config{}))
}

// allFieldMetas returns the env metadata across both the full Config and the
// standalone RelayConfig, deduped by env name. buildEnvironment uses it so a
// relay-only <NAME>_FILE var resolves even when Config never declares it.
func allFieldMetas() []fieldMeta {
	seen := make(map[string]bool)
	var out []fieldMeta
	for _, t := range []reflect.Type{reflect.TypeOf(Config{}), reflect.TypeOf(RelayConfig{})} {
		for _, meta := range fieldMetasOf(t) {
			if seen[meta.envName] {
				continue
			}
			seen[meta.envName] = true
			out = append(out, meta)
		}
	}
	return out
}

// fieldMetasOf reflects over a struct type and returns the env metadata for
// every field that maps to an env var. Fields tagged env:"-" (or untagged) are
// skipped.
func fieldMetasOf(t reflect.Type) []fieldMeta {
	out := make([]fieldMeta, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		name := f.Tag.Get("env")
		if comma := strings.IndexByte(name, ','); comma >= 0 {
			name = name[:comma]
		}
		if name == "" || name == "-" {
			continue
		}
		out = append(out, fieldMeta{
			fieldName:    f.Name,
			envName:      name,
			fileFallback: f.Tag.Get("envFile") == "true",
		})
	}
	return out
}

// Load reads the environment and returns a populated Config or an error if
// any required variable is missing or any value is invalid.
func Load() (*Config, error) {
	cfg, err := parse()
	if err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// LoadMigrate reads the configuration for the migrate subcommand. It parses
// and checks field formats like Load, but skips Validate: a migrate version or
// force run serves no traffic, so it must not need the production serving
// settings (CORS, cookies, signing keys) that Load enforces now that ENV
// defaults to production. It reads only the database URLs, the migrations
// directory and the log level.
func LoadMigrate() (*Config, error) {
	return parse()
}

// parse builds a Config from the environment and checks each field's format.
func parse() (*Config, error) {
	envMap, err := buildEnvironment()
	if err != nil {
		return nil, err
	}
	if _, ok := envMap["RELAY_URLS"]; ok {
		return nil, errors.New("RELAY_URLS was removed: register relay nodes with POST /v1/admin/relay-nodes instead (see https://docs.ggscale.com/wiki/Relay-Operations/), then unset RELAY_URLS")
	}
	cfg := &Config{}
	if err := env.ParseWithOptions(cfg, env.Options{Environment: envMap}); err != nil {
		return nil, renameParseErrors(err)
	}
	_, cfg.AgonesProjectIsolationSet = envMap["AGONES_PROJECT_ISOLATION"]
	cfg.normalize()
	if err := cfg.checkFields(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// buildEnvironment snapshots os.Environ into a map with two ggscale-specific
// adjustments the library doesn't make on its own:
//
//   - a var set to "" is dropped, so set-but-empty behaves as unset (defaults
//     apply, required checks still fire);
//   - the <NAME>_FILE convention is resolved for file-fallback fields: _FILE
//     wins over the plain var, the file content is trimmed of trailing
//     whitespace, and an empty/unreadable file is treated as unset / a hard
//     error respectively.
func buildEnvironment() (map[string]string, error) {
	m := make(map[string]string)
	for _, kv := range os.Environ() {
		eq := strings.IndexByte(kv, '=')
		if eq < 0 {
			continue
		}
		if key, val := kv[:eq], kv[eq+1:]; val != "" {
			m[key] = val
		}
	}
	for _, meta := range allFieldMetas() {
		if !meta.fileFallback {
			continue
		}
		path := m[meta.envName+"_FILE"]
		if path == "" {
			continue
		}
		data, err := os.ReadFile(path) //nolint:gosec // operator-supplied secret path is the documented contract
		if err != nil {
			return nil, fmt.Errorf("read %s_FILE %q: %w", meta.envName, path, err)
		}
		content := strings.TrimRight(string(data), " \t\r\n")
		if content == "" {
			delete(m, meta.envName)
			continue
		}
		m[meta.envName] = content
	}
	return m, nil
}

// renameParseErrors rewrites env.ParseError messages so they name the env var
// instead of the struct field. env.VarIsNotSetError already carries the env
// key, so it passes through untouched.
func renameParseErrors(err error) error {
	var agg env.AggregateError
	if !errors.As(err, &agg) {
		return err
	}
	byField := make(map[string]string)
	for _, meta := range fieldMetas() {
		byField[meta.fieldName] = meta.envName
	}
	renamed := make([]error, 0, len(agg.Errors))
	for _, e := range agg.Errors {
		var pe env.ParseError
		if errors.As(e, &pe) {
			name := byField[pe.Name]
			if name == "" {
				name = pe.Name
			}
			if isCacheTime(name) {
				// pe.Err quotes the value.
				renamed = append(renamed, cacheTimeError(name))
				continue
			}
			renamed = append(renamed, fmt.Errorf("%s: %w", name, pe.Err))
			continue
		}
		renamed = append(renamed, e)
	}
	return errors.Join(renamed...)
}

// normalize applies post-parse cleanup the struct tags can't express:
// the derived ControlPanelEnabled flag, the trimmed metrics token, and CSV
// list hygiene (trim each element, drop empties, nil when nothing remains).
func (c *Config) normalize() {
	c.MetricsAuthToken = strings.TrimSpace(c.MetricsAuthToken)
	c.ControlPanelEnabled = !c.ControlPanelDisabled
	c.CORSAllowedOrigins = normalizeCSV(c.CORSAllowedOrigins)
	c.TrustedProxyCIDRs = normalizeCSV(c.TrustedProxyCIDRs)
	c.RelayEmbeddedURLs = normalizeCSV(c.RelayEmbeddedURLs)
	c.RelaySTUNURLs = normalizeCSV(c.RelaySTUNURLs)
}

func normalizeCSV(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// DeclaredVars returns the list of env-var names this package reads across both
// the full server Config and the standalone RelayConfig, including <name>_FILE
// variants for file-fallback vars. Vars shared by both structs appear once.
// Used by the drift test to compare against .env.example.
func DeclaredVars() []string {
	seen := make(map[string]bool)
	var out []string
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, t := range []reflect.Type{reflect.TypeOf(Config{}), reflect.TypeOf(RelayConfig{})} {
		for _, meta := range fieldMetasOf(t) {
			add(meta.envName)
			if meta.fileFallback {
				add(meta.envName + "_FILE")
			}
		}
	}
	return out
}
