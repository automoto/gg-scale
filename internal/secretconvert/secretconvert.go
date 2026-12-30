// Package secretconvert seals the row data under the data key at startup.
//
// With SERVER_ENC_KEY set, the root key seals the server_secrets rows, one of
// which is the data key, and the data key seals the row data: TOTP secrets,
// Steam Web API keys, and fleet config values. Load opens the data key and
// converts each row that is plain or sealed under a legacy key
// (TWO_FACTOR_ENC_KEY, CREDENTIAL_ENC_KEY, or their database rows) to the
// data format before the server takes requests.
//
// The conversion reads and writes in batches, each in its own transaction,
// with keyset pagination. Each write compares the bytes that it read, so a
// row that a request changed in between is read again, not overwritten. Two
// hosts that convert at the same time both end correct with no lock. A row
// that no key opens stops the start. A second run converts only what is left.
package secretconvert

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/automoto/gg-scale/internal/db"
	"github.com/automoto/gg-scale/internal/secretseal"
	"github.com/automoto/gg-scale/internal/twofactor"
)

// maxRowReads is the number of times the conversion reads a row whose
// compare lost before it stops the start.
const maxRowReads = 5

// progressEvery bounds the rate of the progress log.
const progressEvery = 10 * time.Second

// ErrCannotConvert means that no key opens a stored value, or that the value
// is not in a format that the conversion knows. The error names the table and
// the row, never the content.
var ErrCannotConvert = errors.New("no key opens the stored value")

// ErrRowKeepsChanging means that the compare of a row lost each time it was
// read again.
var ErrRowKeepsChanging = errors.New("the row changed at each read")

// Settings are the inputs of Load.
type Settings struct {
	// TwoFactorEncKey and CredentialEncKey are the legacy keys of the
	// environment (hex). With a root key they only open.
	TwoFactorEncKey  string
	CredentialEncKey string
	// BatchSize is the number of rows of one transaction of the conversion.
	BatchSize int
}

// Keys are the ciphers of the conversion. The legacy ciphers are nil when
// there is no legacy key.
type Keys struct {
	LegacyTwoFactor  *twofactor.Cipher
	LegacyCredential *secretseal.Cipher
	TwoFactor        *twofactor.Cipher
	Credential       *secretseal.Cipher
}

// Result is the count of converted rows for each table.
type Result map[string]int64

// Load returns the two-factor cipher and the credential cipher of the
// server. With no root key it returns the legacy ciphers as before, and
// converts nothing. With a root key it opens the data key (generated when
// its row does not exist), converts the row data, and returns the ciphers of
// the data key.
func Load(ctx context.Context, pool *db.Pool, secrets *secretseal.Store, s Settings, logger *slog.Logger) (*twofactor.Cipher, *secretseal.Cipher, error) {
	if !secrets.Sealed() {
		tf, err := twofactor.Load(ctx, secrets, s.TwoFactorEncKey)
		if err != nil {
			return nil, nil, fmt.Errorf("load two-factor key: %w", err)
		}
		cred, err := secretseal.Load(ctx, secrets, s.CredentialEncKey)
		if err != nil {
			return nil, nil, fmt.Errorf("load credential key: %w", err)
		}
		return tf, cred, nil
	}
	keys, err := loadKeys(ctx, secrets, s)
	if err != nil {
		return nil, nil, err
	}
	if _, err := Run(ctx, pool, keys, s.BatchSize, logger); err != nil {
		return nil, nil, err
	}
	return keys.TwoFactor, keys.Credential, nil
}

func loadKeys(ctx context.Context, secrets *secretseal.Store, s Settings) (Keys, error) {
	legacyTF, err := twofactor.LoadLegacy(ctx, secrets, s.TwoFactorEncKey)
	if err != nil {
		return Keys{}, fmt.Errorf("load legacy two-factor key: %w", err)
	}
	legacyCred, err := secretseal.LoadLegacy(ctx, secrets, s.CredentialEncKey)
	if err != nil {
		return Keys{}, fmt.Errorf("load legacy credential key: %w", err)
	}
	dataKey, err := secretseal.LoadDataKey(ctx, secrets)
	if err != nil {
		return Keys{}, err
	}
	tf, err := twofactor.NewDataCipher(dataKey)
	if err != nil {
		return Keys{}, err
	}
	cred, err := secretseal.NewDataCipher(dataKey)
	if err != nil {
		return Keys{}, err
	}
	return Keys{LegacyTwoFactor: legacyTF, LegacyCredential: legacyCred, TwoFactor: tf, Credential: cred}, nil
}

// Run converts each row that is not in the data format yet and returns the
// count of converted rows for each table. It logs progress at a bounded rate
// and the counts at the end, never a value.
func Run(ctx context.Context, pool *db.Pool, keys Keys, batchSize int, logger *slog.Logger) (Result, error) {
	if batchSize <= 0 {
		return nil, errors.New("secret conversion: the batch size must be positive")
	}
	p := &progress{logger: logger, last: time.Now(), done: Result{}}
	for _, table := range tables {
		p.done[table] = 0
	}
	logger.InfoContext(ctx, "secret conversion: start", "batch_size", batchSize)
	for _, step := range []func(context.Context, *db.Pool, Keys, int, *progress) error{
		convertControlPanelTOTP,
		convertPlayerAccountTOTP,
		convertTenantRows,
	} {
		if err := step(ctx, pool, keys, batchSize, p); err != nil {
			return p.done, err
		}
	}
	for _, table := range tables {
		logger.InfoContext(ctx, "secret conversion: table done", "table", table, "converted", p.done[table])
	}
	return p.done, nil
}

// tables is the order of the end log.
var tables = []string{tableControlPanelTOTP, tablePlayerAccountTOTP, tableProjects, tableFleets}

type progress struct {
	logger *slog.Logger
	last   time.Time
	done   Result
}

func (p *progress) add(ctx context.Context, table string, n int64) {
	p.done[table] += n
	if time.Since(p.last) < progressEvery {
		return
	}
	p.last = time.Now()
	p.logger.InfoContext(ctx, "secret conversion: progress", "table", table, "converted", p.done[table])
}
