package payments

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	redisRunID    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	redisPassword = regexp.MustCompile(`^[0-9a-f]{32,64}$`)
	redisHost     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]*$`)
)

type redisEndpoint struct {
	addr, user, password string
}

func (r redisEndpoint) validate(prefix, runID string) error {
	host, port, err := net.SplitHostPort(r.addr)
	number, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || number == 0 || (!redisHost.MatchString(host) && net.ParseIP(host) == nil) {
		return errors.New(prefix + "_ADDR must be a host and port")
	}
	if !redisRunID.MatchString(runID) {
		return errors.New(prefix + "_RUN_ID must be a lowercase UUID")
	}
	if !redisPassword.MatchString(r.password) {
		return errors.New(prefix + "_WRITER_PASSWORD must be 32 to 64 lowercase hex characters")
	}
	return nil
}

func redisWriter(addr, runID, password string) (func(context.Context, string, string) error, error) {
	endpoint := redisEndpoint{addr, "payment_writer", password}
	if err := endpoint.validate("PLAYGROUND_REDIS", runID); err != nil {
		return nil, err
	}
	return func(ctx context.Context, key, paymentID string) error {
		name := fmt.Sprintf("playground:%s:idempotency:%x", runID, sha256.Sum256([]byte(key)))
		return endpoint.setNX(ctx, name, paymentID, time.Minute)
	}, nil
}

func redisReportWriter(cfg Config) (func(context.Context, report) error, error) {
	endpoint := redisEndpoint{cfg.ReportRedisAddr, "report_writer", cfg.ReportRedisWriterPassword}
	if err := endpoint.validate("PLAYGROUND_REPORT_REDIS", cfg.ReportRedisRunID); err != nil {
		return nil, err
	}
	seconds, err := strconv.ParseUint(cfg.ReportRedisTTLSeconds, 10, 32)
	if err != nil || seconds == 0 || seconds > 86400 {
		return nil, errors.New("PLAYGROUND_REPORT_REDIS_TTL_SECONDS must be an integer from 1 to 86400")
	}
	prefix := "playground:" + cfg.ReportRedisRunID + ":reports:"
	return func(ctx context.Context, result report) error {
		value, err := json.Marshal(result)
		if err != nil {
			return err
		}
		return endpoint.setNX(ctx, prefix+result.ID, string(value), time.Duration(seconds)*time.Second)
	}, nil
}

// One connection per decision. Never retry a SET whose reply may have been lost.
func (r redisEndpoint) setNX(ctx context.Context, key, value string, ttl time.Duration) error {
	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", r.addr)
	if err != nil {
		return errors.New("Redis connection failed")
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if err := redisOK(conn, "AUTH", r.user, r.password); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return redisOK(conn, "SET", key, value, "NX", "PX", strconv.FormatInt(ttl.Milliseconds(), 10))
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
