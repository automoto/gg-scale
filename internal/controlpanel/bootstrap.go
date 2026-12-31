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
//
// The count and the token write run in one transaction that holds the
// first-admin lock of createFirstAdmin, so no host can commit the first admin
// between them. ctx bounds the whole step: when it ends, also during a write
// that blocks, LoadBootstrap returns an error. The rollback on the ended ctx
// fails, pgx closes the connection, and Postgres then frees the lock.
func LoadBootstrap(ctx context.Context, pool *db.Pool, output, tokenFile string, logger *slog.Logger, stderr io.Writer) (*Bootstrap, error) {
	if pool == nil {
		return DisabledBootstrap(), nil
	}
	if logger == nil {
		logger = slog.Default()
	}
	if output != config.BootstrapTokenOutputFile {
		tokenFile = ""
	}
	bootstrap := DisabledBootstrap()
	err := pool.BootstrapQ(ctx, func(tx pgx.Tx) error {
		q := sqlcgen.New(tx)
		if err := q.LockFirstControlPanelAdmin(ctx); err != nil {
			return fmt.Errorf("lock: %w", err)
		}
		count, err := q.CountControlPanelUsers(ctx)
		if err != nil {
			return fmt.Errorf("count users: %w", err)
		}
		if count > 0 {
			return nil
		}
		token, err := randomToken()
		if err != nil {
			return err
		}
		if err := emitWithin(ctx, func() error {
			return emitBootstrapToken(token, output, tokenFile, logger, stderr)
		}); err != nil {
			return err
		}
		bootstrap = NewBootstrap(token, tokenFile)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("control panel bootstrap: %w", err)
	}
	return bootstrap, nil
}

// emitWithin runs emit and stops waiting for it when ctx ends. A write that
// blocks then stays in its goroutine; the caller fails the start.
func emitWithin(ctx context.Context, emit func() error) error {
	done := make(chan error, 1)
	go func() { done <- emit() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("write the bootstrap token: %w", ctx.Err())
	}
}
