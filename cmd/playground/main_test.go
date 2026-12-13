package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthcheck(t *testing.T) {
	for _, status := range []int{200, 503} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/health" {
				t.Errorf("unexpected path %s", r.URL.Path)
			}
			w.WriteHeader(status)
		}))
		err := healthcheck(srv.Listener.Addr().String())
		srv.Close()
		if (err == nil) != (status == 200) {
			t.Errorf("status %d, got %v", status, err)
		}
	}
}
