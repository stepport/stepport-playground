package payments_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestReceiptFailureProfiles(t *testing.T) {
	api := transportAPI(t)
	server := httptest.NewServer(api)
	defer server.Close()
	client := server.Client()
	client.Timeout = 3 * time.Second

	for _, profile := range []string{"disconnect", "truncated"} {
		t.Run(profile, func(t *testing.T) {
			// A transport may transparently retry a GET on a reused connection.
			client.CloseIdleConnections()
			req := receiptRequest(t, server, profile)
			resp, err := client.Do(req)
			if profile == "disconnect" {
				if resp != nil {
					resp.Body.Close()
					t.Fatal("expected connection loss before headers")
				}
				if !errors.Is(err, io.EOF) {
					t.Fatalf("expected EOF before headers, got %v", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(io.LimitReader(resp.Body, 5))
				resp.Body.Close()
				if resp.StatusCode != 200 || resp.ContentLength != 4 || string(body) != "PA" || !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Errorf("expected two of four bytes followed by unexpected EOF, got %d bytes and %v", len(body), err)
				}
			}

			resp = fetchReceipt(t, server, "fixed")
			defer resp.Body.Close()
			body, err := io.ReadAll(io.LimitReader(resp.Body, 5))
			if err != nil || resp.StatusCode != 200 || string(body) != "PAID" {
				t.Fatal("next receipt did not complete normally")
			}
		})
	}
}

func TestReceiptFailureProtocol(t *testing.T) {
	api := transportAPI(t)
	for _, profile := range []string{"disconnect", "truncated", "stall-headers", "stall-body", "stall-prefix"} {
		path := "/test/receipt/" + profile
		for _, version := range [][2]int{{1, 0}, {2, 0}} {
			r := request("GET", path, "")
			r.ProtoMajor, r.ProtoMinor = version[0], version[1]
			response(t, api, r, http.StatusHTTPVersionNotSupported)
		}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, request("HEAD", path, ""))
		if w.Code != http.StatusMethodNotAllowed || w.Header().Get("Allow") != "GET" {
			t.Error("expected the failure profile to require GET")
		}
		r := request("GET", path, "")
		r.Header.Del("Authorization")
		response(t, api, r, http.StatusUnauthorized)
	}
}

func TestStalledReceiptCancellation(t *testing.T) {
	api := transportAPI(t)
	for _, profile := range []string{"stall-headers", "stall-body", "stall-prefix"} {
		t.Run(profile, func(t *testing.T) {
			entered := make(chan struct{})
			done := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				api.ServeHTTP(w, r)
				done <- r.Context().Err()
			}))
			defer server.Close()

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			client := server.Client()
			client.Timeout = 3 * time.Second
			req := receiptRequest(t, server, profile).WithContext(ctx)
			if profile == "stall-headers" {
				go func() {
					select {
					case <-entered:
						cancel()
					case <-ctx.Done():
					}
				}()
				resp, err := client.Do(req)
				if resp != nil {
					resp.Body.Close()
					t.Fatal("response started before cancellation")
				}
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("expected caller cancellation, got %v", err)
				}
			} else {
				resp, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				if resp.StatusCode != 200 || resp.ContentLength != 4 {
					t.Fatal("missing receipt headers")
				}
				if profile == "stall-prefix" {
					var prefix [2]byte
					if _, err := io.ReadFull(resp.Body, prefix[:]); err != nil || string(prefix[:]) != "PA" {
						t.Fatal("missing receipt prefix before cancellation")
					}
				}
				cancel()
				if _, err := io.ReadAll(io.LimitReader(resp.Body, 5)); !errors.Is(err, context.Canceled) {
					t.Fatalf("expected cancellation while reading, got %v", err)
				}
			}
			select {
			case err := <-done:
				if err != context.Canceled {
					t.Fatalf("handler returned without cancellation, got %v", err)
				}
			case <-time.After(1500 * time.Millisecond):
				t.Fatal("stalled receipt did not stop promptly")
			}
		})
	}
}

func TestStalledReceiptShutdown(t *testing.T) {
	server := httptest.NewServer(transportAPI(t))
	defer server.Close()
	start := time.Now()
	resp := fetchReceipt(t, server, "stall-prefix")
	defer resp.Body.Close()
	var prefix [2]byte
	if _, err := io.ReadFull(resp.Body, prefix[:]); err != nil || string(prefix[:]) != "PA" {
		t.Fatal("expected a valid receipt prefix")
	}
	// The service's five-second shutdown budget includes the two-second hold.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- server.Config.Shutdown(ctx) }()
	rest, err := io.ReadAll(io.LimitReader(resp.Body, 5))
	if err != nil || string(rest) != "ID" || time.Since(start) < 2*time.Second {
		t.Fatal("expected the remaining bytes after the bounded pause")
	}
	if err := <-done; err != nil {
		t.Fatalf("graceful shutdown failed: %v", err)
	}
}
