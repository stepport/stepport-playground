// Package payments serves an isolated in-memory payment API.
package payments

import (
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

type service struct {
	payments    store
	customerURL string
	bankURL     string
	token       string
	client      *http.Client
}

// New returns a handler with an empty payment store and no shared test state.
func New(customerURL, bankURL, token string) (http.Handler, error) {
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("PLAYGROUND_TOKEN must be a nonempty token without whitespace")
	}
	for _, raw := range []string{customerURL, bankURL} {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
			u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, errors.New("CUSTOMER_URL and BANK_URL must be HTTP base URLs without credentials, query or fragment")
		}
	}
	s := &service{
		customerURL: strings.TrimRight(customerURL, "/"),
		bankURL:     strings.TrimRight(bankURL, "/"),
		token:       token,
		client: &http.Client{
			Timeout:       500 * time.Millisecond,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusOK, map[string]string{"status": "UP"})
	})
	mux.HandleFunc("POST /payments", s.protect(s.create))
	mux.HandleFunc("GET /payments/{id}", s.protect(s.get))
	return mux, nil
}

func (s *service) protect(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Values("Authorization")
		if len(auth) != 1 || subtle.ConstantTimeCompare([]byte(auth[0]), []byte("Bearer "+s.token)) != 1 {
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

func (s *service) get(w http.ResponseWriter, r *http.Request) {
	p, ok := s.payments.lookup(r.PathValue("id"))
	if !ok {
		fail(w, http.StatusNotFound, "PAYMENT_NOT_FOUND")
		return
	}
	respond(w, http.StatusOK, p)
}

var customerID = regexp.MustCompile(`^[[:xdigit:]]{8}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{4}-[[:xdigit:]]{12}$`)

func (s *service) create(w http.ResponseWriter, r *http.Request) {
	if contentType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || contentType != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE")
		return
	}
	var input request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if dec.Decode(&input) != nil || dec.Decode(new(any)) != io.EOF ||
		!customerID.MatchString(input.CustomerID) || input.Currency != "BRL" {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	if input.Amount <= 0 {
		fail(w, http.StatusBadRequest, "INVALID_AMOUNT")
		return
	}

	ctx, trace := r.Context(), r.Header.Get(correlation)
	var customer struct {
		ID string `json:"id"`
	}
	status, err := s.call(ctx, http.MethodGet, s.customerURL+"/customers/"+input.CustomerID, trace, nil, &customer)
	if status == http.StatusNotFound {
		fail(w, http.StatusUnprocessableEntity, "CUSTOMER_NOT_FOUND")
		return
	}
	if err != nil || customer.ID != input.CustomerID {
		dependencyError(w, "CUSTOMER", err)
		return
	}

	var bank struct {
		Decision string `json:"decision"`
	}
	_, err = s.call(ctx, http.MethodPost, s.bankURL+"/authorizations", trace, &input, &bank)
	if err != nil || (bank.Decision != "AUTHORIZED" && bank.Decision != "DECLINED") {
		dependencyError(w, "BANK", err)
		return
	}
	p := s.payments.record(input, bank.Decision)
	w.Header().Set("Location", "/payments/"+p.ID)
	respond(w, http.StatusCreated, p)
}

func fail(w http.ResponseWriter, status int, code string) {
	respond(w, status, map[string]string{"code": code})
}

func respond(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(value)
}
