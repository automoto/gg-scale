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
// with keyset pagination. Each write compares a SHA-256 of the bytes that it
// read, so a row that a request changed in between is read again, not
// overwritten. Two hosts that convert at the same time both end correct with
// no lock. A row that no key opens stops the start. A second run converts
// only what is left.
package secretconvert

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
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

// ErrCannotConvert means that rows of the row data do not convert: no key
// opens them, or the value is not in a format that the conversion knows. The
// error gives each table, the count, the first row ids, the causes and the
// settings to check, never a value.
var ErrCannotConvert = errors.New("rows do not convert")

// maxReportedIDs and maxReportedCauses bound the ids and the causes that the
// error and the log give for each table.
const (
	maxReportedIDs    = 20
	maxReportedCauses = 5
)

// skipSetting is the setting that lets a start leave rows that do not
// convert.
const skipSetting = "SECRET_CONVERSION_SKIP_UNREADABLE"

// keySettings is the setting that holds the legacy key of each table.
var keySettings = map[string]string{
	tableControlPanelTOTP:  "TWO_FACTOR_ENC_KEY",
	tablePlayerAccountTOTP: "TWO_FACTOR_ENC_KEY",
	tableProjects:          "CREDENTIAL_ENC_KEY",
	tableFleets:            "CREDENTIAL_ENC_KEY",
}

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
	// SkipUnreadable lets the start continue when rows do not convert. They
	// stay as they are, and each start logs them.
	SkipUnreadable bool
}

// Options are the options of Run.
type Options struct {
	BatchSize      int
	SkipUnreadable bool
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
// converts nothing. With a root key it opens the data key (secretseal.OpenStore
// made it), converts the row data, and returns the ciphers of the data key.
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
	if err := checkTenantFunctionOwner(ctx, pool); err != nil {
		return nil, nil, err
	}
	keys, err := loadKeys(ctx, secrets, s)
	if err != nil {
		return nil, nil, err
	}
	if _, err := Run(ctx, pool, keys, Options{BatchSize: s.BatchSize, SkipUnreadable: s.SkipUnreadable}, logger); err != nil {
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
// count of converted rows for each table. A row that does not convert is
// left as it is and the run goes on. At the end Run logs each table with
// such rows, and returns an error unless opts.SkipUnreadable is set. It logs
// progress at a bounded rate and the counts at the end, never a value.
func Run(ctx context.Context, pool *db.Pool, keys Keys, opts Options, logger *slog.Logger) (Result, error) {
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		return nil, errors.New("secret conversion: the batch size must be positive")
	}
	p := &progress{logger: logger, last: time.Now(), done: Result{}, failed: map[string]*failure{}}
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
	return p.done, p.report(ctx, opts.SkipUnreadable)
}

// tables is the order of the end log.
var tables = []string{tableControlPanelTOTP, tablePlayerAccountTOTP, tableProjects, tableFleets}

type progress struct {
	logger *slog.Logger
	last   time.Time
	done   Result
	failed map[string]*failure
}

// failure is the rows of one table that do not convert.
type failure struct {
	count  int
	ids    []string
	causes []string
	errs   []error
}

// fail records a row that does not convert. The cause text has no part of
// the value: the convert functions name the key and the frame, not the
// content.
func (p *progress) fail(table, id string, cause error) {
	f := p.failed[table]
	if f == nil {
		f = &failure{}
		p.failed[table] = f
	}
	f.count++
	if len(f.ids) < maxReportedIDs {
		f.ids = append(f.ids, id)
	}
	if len(f.causes) < maxReportedCauses && !slices.Contains(f.causes, cause.Error()) {
		f.causes = append(f.causes, cause.Error())
		f.errs = append(f.errs, cause)
	}
}

// report logs each table with rows that do not convert: a warning when they
// are skipped, an error otherwise, which it then returns.
func (p *progress) report(ctx context.Context, skip bool) error {
	var parts []string
	var causes []error
	for _, table := range tables {
		f := p.failed[table]
		if f == nil {
			continue
		}
		attrs := []any{
			"table", table, "count", f.count, "ids", strings.Join(f.ids, ", "),
			"causes", strings.Join(f.causes, "; "), "check", keySettings[table], "skip_setting", skipSetting,
		}
		if skip {
			p.logger.WarnContext(ctx, "secret conversion: rows do not convert; they are left as they are and stay unusable", attrs...)
			continue
		}
		p.logger.ErrorContext(ctx, "secret conversion: rows do not convert", attrs...)
		parts = append(parts, fmt.Sprintf("%s: %d %s (ids %s%s; causes: %s; check %s)",
			table, f.count, rowWord(f.count), strings.Join(f.ids, ", "), more(f), strings.Join(f.causes, "; "), keySettings[table]))
		causes = append(causes, f.errs...)
	}
	if len(parts) == 0 {
		return nil
	}
	return &unreadableError{
		text:   fmt.Sprintf("secret conversion: %s: %s; set %s=true to start and leave these rows unusable", ErrCannotConvert, strings.Join(parts, "; "), skipSetting),
		causes: append([]error{ErrCannotConvert}, causes...),
	}
}

func rowWord(n int) string {
	if n == 1 {
		return "row"
	}
	return "rows"
}

func more(f *failure) string {
	if f.count > len(f.ids) {
		return ", ..."
	}
	return ""
}

// unreadableError is the error of rows that do not convert. It wraps
// ErrCannotConvert and the first cause of each kind.
type unreadableError struct {
	text   string
	causes []error
}

func (e *unreadableError) Error() string   { return e.text }
func (e *unreadableError) Unwrap() []error { return e.causes }

func (p *progress) add(ctx context.Context, table string, n int64) {
	p.done[table] += n
	if time.Since(p.last) < progressEvery {
		return
	}
	p.last = time.Now()
	p.logger.InfoContext(ctx, "secret conversion: progress", "table", table, "converted", p.done[table])
}
