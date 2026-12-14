package payments

import (
	"context"
	"errors"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5"
)

func postgresWriter(raw string) (func(context.Context, payment) error, error) {
	invalid := errors.New("PLAYGROUND_POSTGRES_URL must be a PostgreSQL URL with a host, user and database")
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") ||
		u.Hostname() == "" || u.User.Username() == "" || strings.Trim(u.Path, "/") == "" || u.Fragment != "" {
		return nil, invalid
	}
	cfg, err := pgx.ParseConfig(raw)
	if err != nil {
		return nil, invalid
	}
	cfg.RuntimeParams["statement_timeout"] = defaultTimeout.String()
	cfg.DefaultQueryExecMode = pgx.QueryExecModeExec

	// Each creation owns a short-lived connection. A single autocommit
	// INSERT waits for commit confirmation without a transaction retry.
	return func(ctx context.Context, p payment) error {
		conn, err := pgx.ConnectConfig(ctx, cfg)
		if err != nil {
			return err
		}
		defer conn.Close(ctx)
		tag, err := conn.Exec(ctx, `INSERT INTO playground.payment_creations
			(id, customer_id, amount, currency, status) VALUES ($1, $2, $3, $4, $5)`,
			p.ID, p.CustomerID, p.Amount, p.Currency, p.Status)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("expected one payment creation")
		}
		return nil
	}, nil
}
