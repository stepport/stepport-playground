// Package payments serves an isolated in-memory payment API.
package payments

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const correlation = "X-Correlation-ID"
const maxBody = 64 << 10
const defaultTimeout = 500 * time.Millisecond

// Config sets dependency URLs and caller credentials. A zero BankTimeout uses 500 ms.
// Leave the optional stores unset for in-memory payments and reports.
type Config struct {
	CustomerURL, BankURL, NotificationURL            string
	PostgresURL                                      string
	RabbitMQURL, RabbitMQTestToken                   string
	RedisAddr, RedisRunID, RedisWriterPassword       string
	ReportRedisAddr, ReportRedisRunID                string
	ReportRedisWriterPassword, ReportRedisTTLSeconds string
	S3                                               *S3Config
	Token                                            string
	BankTimeout                                      time.Duration
}

// Handler serves payments and owns their state and notification workers.
type Handler struct {
	mux                  *http.ServeMux
	payments             store
	customerURL, bankURL string
	token                string
	bankTimeout          time.Duration
	insertCreation       func(context.Context, payment) error
	writeReplay          func(ctx context.Context, key, paymentID string) error
	publish              authorizationPublisher
	refunds              *refundWorker
	notifications        notifier
	streams              streamRegistry
	reports              reportRegistry
	cursorKey            [32]byte
}

// New creates an isolated payment store. Call Close to stop all workers.
func New(cfg Config) (*Handler, error) {
	if cfg.Token == "" || strings.ContainsAny(cfg.Token, " \t\r\n") {
		return nil, errors.New("PLAYGROUND_TOKEN must be a nonempty token without whitespace")
	}
	if cfg.BankTimeout < 0 {
		return nil, errors.New("BANK_TIMEOUT cannot be negative")
	}
	if cfg.BankTimeout == 0 {
		cfg.BankTimeout = defaultTimeout
	}
	for name, raw := range map[string]string{
		"CUSTOMER_URL": cfg.CustomerURL, "BANK_URL": cfg.BankURL, "NOTIFICATION_URL": cfg.NotificationURL,
	} {
		if name == "NOTIFICATION_URL" && raw == "" {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
			u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
			return nil, errors.New(name + " must be an HTTP base URL without credentials, query or fragment")
		}
	}
	mux := http.NewServeMux()
	s := &Handler{
		mux:         mux,
		customerURL: strings.TrimRight(cfg.CustomerURL, "/"),
		bankURL:     strings.TrimRight(cfg.BankURL, "/"),
		bankTimeout: cfg.BankTimeout,
		token:       cfg.Token,
	}
	replay := cfg.RedisAddr != "" || cfg.RedisRunID != "" || cfg.RedisWriterPassword != ""
	reports := cfg.ReportRedisAddr != "" || cfg.ReportRedisRunID != "" ||
		cfg.ReportRedisWriterPassword != "" || cfg.ReportRedisTTLSeconds != ""
	if cfg.S3 != nil {
		if replay || reports || cfg.PostgresURL != "" || cfg.RabbitMQURL != "" || cfg.RabbitMQTestToken != "" {
			return nil, errors.New("run S3 separately from Redis, PostgreSQL and RabbitMQ")
		}
		if err := cfg.S3.validate(cfg.Token); err != nil {
			return nil, err
		}
		s.reports.write = cfg.S3.writer(s3Transport())
	}
	if replay && reports || (replay || reports) && cfg.PostgresURL != "" {
		return nil, errors.New("choose only one of Redis replay, Redis reports or PostgreSQL for this run")
	}
	var broker *url.URL
	if cfg.RabbitMQURL != "" {
		if replay || reports || cfg.PostgresURL != "" {
			return nil, errors.New("run RabbitMQ separately from Redis and PostgreSQL")
		}
		var err error
		broker, err = rabbitAddress(cfg.RabbitMQURL)
		if err != nil {
			return nil, err
		}
		s.publish = authorizationEvents(broker)
	}
	if cfg.RabbitMQTestToken != "" {
		if broker == nil || !rabbitPassword.MatchString(cfg.RabbitMQTestToken) || cfg.RabbitMQTestToken == cfg.Token {
			return nil, errors.New("PLAYGROUND_RABBITMQ_TEST_TOKEN requires RabbitMQ and a distinct 64-character lowercase hex token")
		}
		if password, _ := broker.User.Password(); password == cfg.RabbitMQTestToken {
			return nil, errors.New("PLAYGROUND_RABBITMQ_TEST_TOKEN must differ from the broker password")
		}
	}
	if reports {
		write, err := redisReportWriter(cfg)
		if err != nil {
			return nil, err
		}
		s.reports.write = write
	}
	if replay {
		write, err := redisWriter(cfg.RedisAddr, cfg.RedisRunID, cfg.RedisWriterPassword)
		if err != nil {
			return nil, err
		}
		s.writeReplay = write
	}
	if cfg.PostgresURL != "" {
		insert, err := postgresWriter(cfg.PostgresURL)
		if err != nil {
			return nil, err
		}
		s.insertCreation = insert
	}
	if cfg.NotificationURL != "" {
		s.notifications.url = strings.TrimRight(cfg.NotificationURL, "/") + "/notifications"
		s.notifications.ctx, s.notifications.cancel = context.WithCancel(context.Background())
	}
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		if s.refunds != nil && !s.refunds.ready.Load() {
			fail(w, http.StatusServiceUnavailable, "CONSUMER_UNAVAILABLE")
			return
		}
		respond(w, http.StatusOK, map[string]string{"status": "UP"})
	})
	mux.HandleFunc("POST /payments", s.protect(s.create))
	mux.HandleFunc("GET /payments", s.protect(s.list))
	mux.HandleFunc("GET /payments/{id}", s.protect(s.get))
	mux.HandleFunc("PATCH /payments/{id}", s.protect(s.update))
	mux.HandleFunc("DELETE /payments/{id}", s.protect(s.remove))
	mux.HandleFunc("POST /payments/{id}/refund", s.protect(s.refund))
	mux.HandleFunc("POST /payments/{id}/attachments", s.protect(s.attachments))
	mux.HandleFunc("OPTIONS /payments/{id}", metadata)
	s.registerReports(mux)
	s.registerStreams(mux)
	rand.Read(s.cursorKey[:])
	registerTestRoutes(mux, s)
	if cfg.RabbitMQTestToken != "" {
		s.registerRefundControls(cfg.RabbitMQTestToken)
		s.refunds = startRefundWorker(broker, &s.payments)
	}
	return s, nil
}

func (s *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Handler) protect(next http.HandlerFunc) http.HandlerFunc {
	return protectWith(s.token, next)
}

func protectWith(token string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Values("Authorization")
		if len(auth) != 1 || subtle.ConstantTimeCompare([]byte(auth[0]), []byte("Bearer "+token)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			fail(w, http.StatusUnauthorized, "UNAUTHORIZED")
			return
		}
		trace := r.Header.Values(correlation)
		if len(trace) != 1 || strings.TrimSpace(trace[0]) == "" {
			fail(w, http.StatusBadRequest, "MISSING_CORRELATION_ID")
			return
		}
		w.Header().Set(correlation, trace[0])
		next(w, r)
	}
}

var customerID = regexp.MustCompile(`^[[:xdigit:]]{8}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{12}$`)

func decodeRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	if contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || len(r.Header.Values("Content-Type")) != 1 || contentType != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE")
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if dec.Decode(target) != nil || dec.Decode(new(any)) != io.EOF {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return false
	}
	return true
}

func paymentInput(w http.ResponseWriter, r *http.Request) (request, bool) {
	var input request
	if !decodeRequest(w, r, &input) {
		return input, false
	}
	if !customerID.MatchString(input.CustomerID) || input.Currency != "BRL" {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return input, false
	}
	if input.Amount <= 0 {
		fail(w, http.StatusBadRequest, "INVALID_AMOUNT")
		return input, false
	}
	return input, true
}

func (s *Handler) create(w http.ResponseWriter, r *http.Request) {
	input, ok := paymentInput(w, r)
	if !ok {
		return
	}

	keys := r.Header.Values("Idempotency-Key")
	if len(keys) > 1 || len(keys) == 1 && strings.TrimSpace(keys[0]) == "" {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	ctx, trace := r.Context(), r.Header.Get(correlation)
	if key == "" {
		result, _ := s.authorize(ctx, trace, key, input)
		result.write(w)
		return
	}

	entry, existing := s.payments.reserve(key, input)
	if existing {
		if entry.input != input {
			fail(w, http.StatusConflict, "IDEMPOTENCY_CONFLICT")
			return
		}
		select {
		case <-entry.done:
			entry.result.write(w)
		case <-ctx.Done():
		}
		return
	}
	result, bankCalled := s.authorize(ctx, trace, key, input)
	s.payments.complete(key, entry, result, bankCalled)
	result.write(w)
}

type creation struct {
	payment payment
	status  int
	code    string
}

func (c creation) write(w http.ResponseWriter) {
	if c.code != "" {
		fail(w, c.status, c.code)
		return
	}
	w.Header().Set("Location", "/payments/"+c.payment.ID)
	respond(w, http.StatusCreated, c.payment)
}

// Once the bank is contacted even a timeout may represent a charge.
func (s *Handler) authorize(ctx context.Context, trace, key string, input request) (result creation, bankCalled bool) {
	var customer struct {
		ID string `json:"id"`
	}
	lookup := s.customerURL + "/customers/" + input.CustomerID
	status, err := call(ctx, http.MethodGet, lookup, trace, defaultTimeout, nil, &customer)
	if status == http.StatusServiceUnavailable {
		status, err = call(ctx, http.MethodGet, lookup, trace, defaultTimeout, nil, &customer)
		if status == http.StatusServiceUnavailable {
			return creation{status: http.StatusServiceUnavailable, code: "CUSTOMER_UNAVAILABLE"}, false
		}
	}
	if status == http.StatusNotFound {
		return creation{status: http.StatusUnprocessableEntity, code: "CUSTOMER_NOT_FOUND"}, false
	}
	if err != nil || customer.ID != input.CustomerID {
		return dependencyError("CUSTOMER", err), false
	}

	var bank struct {
		Decision string `json:"decision"`
	}
	_, err = call(ctx, http.MethodPost, s.bankURL+"/authorizations", trace, s.bankTimeout, &input, &bank)
	if err != nil || (bank.Decision != "AUTHORIZED" && bank.Decision != "DECLINED") {
		return dependencyError("BANK", err), true
	}
	p := newPayment(input, bank.Decision)
	if s.insertCreation != nil || (key != "" && s.writeReplay != nil) {
		// Keep the key reserved until confirmation. Even a lost acknowledgement
		// must leave a final result so a replay cannot charge again.
		writeCtx, cancel := context.WithTimeout(ctx, defaultTimeout)
		defer cancel()
		if s.insertCreation != nil {
			err = s.insertCreation(writeCtx, p)
		} else {
			err = s.writeReplay(writeCtx, key, p.ID)
		}
		if err != nil {
			return creation{status: http.StatusServiceUnavailable, code: "PAYMENT_STORAGE_UNAVAILABLE"}, true
		}
	}
	s.payments.record(p)
	if p.Status == "AUTHORIZED" {
		s.notifications.dispatch(p.ID, trace)
		if s.publish != nil {
			// A disconnected caller cannot undo an authorization. Keep the key
			// reserved through one bounded attempt and always retain the 201.
			publishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultTimeout)
			defer cancel()
			s.publish(publishCtx, p, trace)
		}
	}
	return creation{payment: p}, true
}

func fail(w http.ResponseWriter, status int, code string) {
	respond(w, status, map[string]string{"code": code})
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}
