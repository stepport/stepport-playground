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
