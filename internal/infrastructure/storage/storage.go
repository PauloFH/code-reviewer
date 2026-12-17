// Package storage implements the domain repositories on PostgreSQL.
package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/paulofh/code-reviewer/internal/domain"
)

type Repository struct {
	db  *sql.DB
	enc *encryptor
}

// maxOpenConns stays well below the shared server's max_connections (100 for every app).
const maxOpenConns = 10

// Open connects to databaseURL, migrates the schema and makes the stored
// secrets usable with encKey (base64 AES-256 key; empty = no secrets allowed):
// it fails when the key cannot decrypt what is stored.
func Open(databaseURL, encKey string) (*Repository, error) {
	cfg, err := pgx.ParseConfig(databaseURL)
	if err != nil {
		// pgx redacts the password from this error.
		return nil, fmt.Errorf("parsing DATABASE_URL: %w", err)
	}
	// The cluster runs in America/Sao_Paulo: pin the session to UTC so date() and
	// friends see the same day the code computes, and scan timestamps as UTC.
	cfg.RuntimeParams["timezone"] = "UTC"
	// Nenhuma consulta presa segura uma conexão do pool para sempre (a URL pode trocar o valor).
	if _, ok := cfg.RuntimeParams["statement_timeout"]; !ok {
		cfg.RuntimeParams["statement_timeout"] = "60s"
	}
	db := stdlib.OpenDB(*cfg, stdlib.OptionAfterConnect(scanTimestampsInUTC))
	db.SetMaxOpenConns(maxOpenConns)
	db.SetConnMaxIdleTime(5 * time.Minute)

	r := &Repository{db: db}
	if err := r.open(encKey); err != nil {
		db.Close()
		return nil, err
	}
	return r, nil
}

func scanTimestampsInUTC(_ context.Context, conn *pgx.Conn) error {
	conn.TypeMap().RegisterType(&pgtype.Type{
		Name: "timestamptz", OID: pgtype.TimestamptzOID,
		Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC},
	})
	return nil
}

// connectWait is how long Open keeps retrying the first connection. A pod's
// network is not routed in its first second in the cluster ("no route to
// host"), and failing there only gets the pod restarted.
var connectWait = 30 * time.Second

func (r *Repository) open(encKey string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := r.ping(ctx); err != nil {
		return fmt.Errorf("connecting to postgres: %w", err)
	}
	if err := runMigrations(ctx, r.db); err != nil {
		return fmt.Errorf("running migrations: %w", err)
	}
	if encKey != "" {
		enc, err := newEncryptor(encKey)
		if err != nil {
			return err
		}
		r.enc = enc
	}
	return r.verifyKey()
}

func (r *Repository) ping(ctx context.Context) error {
	deadline := time.Now().Add(connectWait)
	for {
		err := r.db.PingContext(ctx)
		if err == nil || time.Now().After(deadline) || ctx.Err() != nil {
			return err
		}
		time.Sleep(time.Second)
	}
}

// verifyKey decrypts one stored secret, if any, so a wrong or missing key
// fails the boot instead of every later read. Every encrypted column counts:
// a database holding only a webhook secret must fail as well.
func (r *Repository) verifyKey() error {
	var sample string
	err := r.db.QueryRow(`
		SELECT v FROM (
			SELECT api_key_enc AS v FROM ai_configs WHERE api_key_enc <> ''
			UNION ALL SELECT oauth_access_enc FROM ai_configs WHERE oauth_access_enc <> ''
			UNION ALL SELECT oauth_refresh_enc FROM ai_configs WHERE oauth_refresh_enc <> ''
			UNION ALL SELECT token FROM clients WHERE token <> ''
			UNION ALL SELECT webhook_secret FROM clients WHERE webhook_secret <> ''
		) s LIMIT 1`).Scan(&sample)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("sampling stored secrets: %w", err)
	}
	if _, err := r.decryptField(sample); err != nil {
		return fmt.Errorf("stored secrets cannot be decrypted with the configured key: %w", err)
	}
	return nil
}

func (r *Repository) Close() error { return r.db.Close() }

func (r *Repository) Prompts() domain.PromptRepository { return newPromptLibrary(r.db) }

func (r *Repository) ReviewProfiles() domain.ReviewProfileRepository {
	return newReviewProfileLibrary(r.db)
}

func (r *Repository) AIConfigs() domain.AIConfigRepository { return newAIConfigLibrary(r) }

type scanner interface {
	Scan(dest ...any) error
}

// SQLSTATE codes, https://www.postgresql.org/docs/current/errcodes-appendix.html
const (
	uniqueViolation     = "23505"
	foreignKeyViolation = "23503"
)

func isUnique(err error) bool { return isConstraint(err, uniqueViolation) }

func isConstraint(err error, code string) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == code
}

// affectedOne turns a write that matched no row into domain.ErrNotFound.
func affectedOne(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return domain.ErrNotFound
	}
	return nil
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ErrNotFound
	}
	return err
}

// params numbers bind parameters for SQL built piece by piece.
type params struct{ args []any }

// add binds v and returns its placeholder ($1, $2, ...).
func (p *params) add(v any) string {
	p.args = append(p.args, v)
	return fmt.Sprintf("$%d", len(p.args))
}

func now() time.Time { return time.Now().UTC() }
