package controlpanel

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/automoto/gg-scale/internal/config"
	"github.com/automoto/gg-scale/internal/db"
	sqlcgen "github.com/automoto/gg-scale/internal/db/sqlc"
)

// Bootstrap tracks the first-run control panel setup token.
type Bootstrap struct {
	mu            sync.Mutex
	pending       bool
	hash          [32]byte
	tokenFilePath string
}

// NewBootstrap returns a pending bootstrap guard for token. tokenFilePath is
// the on-disk location where the token was written. It is empty when the
// output is "log" (the token went to stderr). The setup page uses it to tell
// the operator where to read the token.
func NewBootstrap(token, tokenFilePath string) *Bootstrap {
	return &Bootstrap{
		pending:       true,
		hash:          sha256.Sum256([]byte(token)),
		tokenFilePath: tokenFilePath,
	}
}

// DisabledBootstrap returns a bootstrap guard with setup disabled.
func DisabledBootstrap() *Bootstrap {
	return &Bootstrap{}
}

// Pending reports whether first-run setup is still available.
func (b *Bootstrap) Pending() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.pending
}

// TokenFilePath returns the on-disk path the bootstrap token was written to,
// or "" if the output is "log" or the bootstrap is nil.
func (b *Bootstrap) TokenFilePath() string {
	if b == nil {
		return ""
	}
	return b.tokenFilePath
}

func (b *Bootstrap) tokenMatches(token string) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.pending {
		return false
	}
	got := sha256.Sum256([]byte(token))
	return subtle.ConstantTimeCompare(got[:], b.hash[:]) == 1
}

func (b *Bootstrap) complete() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending = false
}

// emitBootstrapToken sends the token to the selected output: for "file" it
// writes tokenFile (owner-only), for "log" it prints the token to w. The log
// record never holds the token value.
func emitBootstrapToken(token, output, tokenFile string, logger *slog.Logger, w io.Writer) error {
	switch output {
	case config.BootstrapTokenOutputFile:
		if tokenFile == "" {
			return fmt.Errorf("control panel bootstrap token: the file output needs CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE")
		}
		if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
			return fmt.Errorf("write control panel bootstrap token file: %w", err)
		}
		logger.Warn("control panel bootstrap token written to file",
			"path", "/v1/control-panel/setup",
			"token_file", tokenFile)
		return nil
	case config.BootstrapTokenOutputLog:
		logger.Warn("control panel bootstrap token printed to stderr; each person who can read these logs can create the first admin",
			"path", "/v1/control-panel/setup",
			"hint", "set CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT=file and CONTROL_PANEL_BOOTSTRAP_TOKEN_FILE to keep the token out of the logs")
		_, _ = fmt.Fprintf(w, "\n  GG Scale bootstrap token: %s\n\n", token)
		return nil
	}
	return fmt.Errorf("control panel bootstrap token: CONTROL_PANEL_BOOTSTRAP_TOKEN_OUTPUT %q must be file or log", output)
}

// LoadBootstrap builds a first-run bootstrap guard from the control panel users
// table. When no users exist it sends a one-time token to the selected output
// (tokenFile for "file", stderr for "log"), then returns a pending Bootstrap.
// When a user exists it sends nothing.
func LoadBootstrap(ctx context.Context, pool *db.Pool, output, tokenFile string, logger *slog.Logger, stderr io.Writer) (*Bootstrap, error) {
	if pool == nil {
		return DisabledBootstrap(), nil
	}
	var count int64
	if err := pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		var err error
		count, err = sqlcgen.New(tx).CountControlPanelUsers(ctx)
		return err
	}); err != nil {
		return nil, fmt.Errorf("control panel bootstrap count users: %w", err)
	}
	if count > 0 {
		return DisabledBootstrap(), nil
	}

	token, err := randomToken()
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	if err := emitBootstrapToken(token, output, tokenFile, logger, stderr); err != nil {
		return nil, err
	}
	if output != config.BootstrapTokenOutputFile {
		tokenFile = ""
	}
	return NewBootstrap(token, tokenFile), nil
}
