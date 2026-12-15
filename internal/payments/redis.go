package payments

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
)

var (
	redisRunID    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	redisPassword = regexp.MustCompile(`^[0-9a-f]{32,64}$`)
	redisHost     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*$`)
)

func redisWriter(addr, runID, password string) (func(context.Context, string, string) error, error) {
	host, port, err := net.SplitHostPort(addr)
	number, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || number == 0 || (!redisHost.MatchString(host) && net.ParseIP(host) == nil) {
		return nil, errors.New("PLAYGROUND_REDIS_ADDR must be a host and port")
	}
	if !redisRunID.MatchString(runID) {
		return nil, errors.New("PLAYGROUND_REDIS_RUN_ID must be a lowercase UUID")
	}
	if !redisPassword.MatchString(password) {
		return nil, errors.New("PLAYGROUND_REDIS_WRITER_PASSWORD must be 32 to 64 lowercase hex characters")
	}

	// One connection per decision. Never retry a SET whose reply may have
	// been lost. The in-memory attempt owns the outcome, even after expiry.
	return func(ctx context.Context, key, paymentID string) error {
		var dialer net.Dialer
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return errors.New("Redis connection failed")
		}
		defer conn.Close()
		stop := context.AfterFunc(ctx, func() { conn.Close() })
		defer stop()
		if err := redisOK(conn, "AUTH", "payment_writer", password); err != nil {
			return err
		}
		name := fmt.Sprintf("playground:%s:idempotency:%x", runID, sha256.Sum256([]byte(key)))
		if err := ctx.Err(); err != nil {
			return err
		}
		return redisOK(conn, "SET", name, paymentID, "NX", "PX", "60000")
	}, nil
}

// Both RESP2 commands require exactly +OK. Null (NX collision), errors and
// partial replies all fail closed. Never echo the command or server response.
func redisOK(conn net.Conn, args ...string) error {
	var command strings.Builder
	fmt.Fprintf(&command, "*%d\r\n", len(args))
	for _, arg := range args {
		fmt.Fprintf(&command, "$%d\r\n%s\r\n", len(arg), arg)
	}
	if _, err := io.WriteString(conn, command.String()); err != nil {
		return errors.New("Redis command failed")
	}
	var reply [5]byte
	if _, err := io.ReadFull(conn, reply[:]); err != nil || string(reply[:]) != "+OK\r\n" {
		return errors.New("Redis command unconfirmed")
	}
	return nil
}
