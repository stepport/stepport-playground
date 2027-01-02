package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/stepport/stepport-playground/internal/payments"
)

func main() {
	check := flag.Bool("healthcheck", false, "check the local server and exit")
	flag.Parse()
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:9090"
	}
	if *check {
		if err := healthcheck(addr); err != nil {
			log.Fatal(err)
		}
		return
	}

	handler, err := newHandler()
	if err != nil {
		log.Fatal(err)
	}
	server := http.Server{
		Addr: addr, Handler: handler,
		ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	server.RegisterOnShutdown(handler.StopStreams)
	server.RegisterOnShutdown(handler.StopReports)
	log.Printf("Listening on %s", addr)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err = serve(ctx, &server)
	stop()
	handler.Close()
	if err != nil {
		log.Fatal(err)
	}
}

func newHandler() (*payments.Handler, error) {
	s3, err := s3Config()
	if err != nil {
		return nil, err
	}
	cfg := payments.Config{
		CustomerURL:               os.Getenv("CUSTOMER_URL"),
		BankURL:                   os.Getenv("BANK_URL"),
		NotificationURL:           os.Getenv("NOTIFICATION_URL"),
		PostgresURL:               os.Getenv("PLAYGROUND_POSTGRES_URL"),
		RabbitMQURL:               os.Getenv("PLAYGROUND_RABBITMQ_URL"),
		RabbitMQTestToken:         os.Getenv("PLAYGROUND_RABBITMQ_TEST_TOKEN"),
		RedisAddr:                 os.Getenv("PLAYGROUND_REDIS_ADDR"),
		RedisRunID:                os.Getenv("PLAYGROUND_REDIS_RUN_ID"),
		RedisWriterPassword:       os.Getenv("PLAYGROUND_REDIS_WRITER_PASSWORD"),
		ReportRedisAddr:           os.Getenv("PLAYGROUND_REPORT_REDIS_ADDR"),
		ReportRedisRunID:          os.Getenv("PLAYGROUND_REPORT_REDIS_RUN_ID"),
		ReportRedisWriterPassword: os.Getenv("PLAYGROUND_REPORT_REDIS_WRITER_PASSWORD"),
		ReportRedisTTLSeconds:     os.Getenv("PLAYGROUND_REPORT_REDIS_TTL_SECONDS"),
		S3:                        s3,
		Token:                     os.Getenv("PLAYGROUND_TOKEN"),
	}
	if raw := os.Getenv("BANK_TIMEOUT"); raw != "" {
		timeout, err := time.ParseDuration(raw)
		// Leave room in the 10 s write deadline for reading the body,
		// two 500 ms customer calls, an optional write and the response.
		if err != nil || timeout <= 0 || timeout > 3*time.Second {
			return nil, errors.New("BANK_TIMEOUT must be a positive duration up to 3s")
		}
		cfg.BankTimeout = timeout
	}
	return payments.New(cfg)
}

// Even an empty setting opts in. Reject typos and credentials for other roles.
func s3Config() (*payments.S3Config, error) {
	var cfg payments.S3Config
	enabled := false
	for _, entry := range os.Environ() {
		field, ok := strings.CutPrefix(entry, "PLAYGROUND_S3_")
		if !ok {
			continue
		}
		enabled = true
		name, value, _ := strings.Cut(field, "=")
		switch name {
		case "ENDPOINT":
			cfg.Endpoint = value
		case "REGION":
			cfg.Region = value
		case "BUCKET":
			cfg.Bucket = value
		case "PREFIX":
			cfg.Prefix = value
		case "WRITER_SECRET":
			cfg.WriterSecret = value
		default:
			return nil, errors.New("unsupported PLAYGROUND_S3_ setting")
		}
	}
	if !enabled {
		return nil, nil
	}
	for _, name := range []string{"AWS_ENDPOINT_URL", "AWS_ENDPOINT_URL_S3"} {
		if _, set := os.LookupEnv(name); set {
			return nil, errors.New("the local S3 profile forbids AWS endpoint overrides")
		}
	}
	return &cfg, nil
}

func serve(ctx context.Context, server *http.Server) error {
	finished := make(chan error, 1)
	go func() { finished <- server.ListenAndServe() }()
	select {
	case err := <-finished:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	}
}

func healthcheck(addr string) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	if host == "::" {
		host = "::1"
	}
	client := http.Client{Timeout: 2 * time.Second}
	res, err := client.Get("http://" + net.JoinHostPort(host, port) + "/health")
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("health check returned %d", res.StatusCode)
	}
	return nil
}
