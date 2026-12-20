package payments

import (
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// These routes exercise the HTTP client without reading or changing payments.
func registerTestRoutes(mux *http.ServeMux, s *Handler) {
	mux.HandleFunc("GET /test/receipt/{profile}", s.protect(serveReceipt))
	mux.HandleFunc("GET /test/cookies", s.protect(echoLocale))
	mux.HandleFunc("GET /test/redirect", s.protect(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/health", http.StatusFound)
	}))
	mux.HandleFunc("POST /test/xml", s.protect(echoXML))
}

func serveReceipt(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}

	profile := r.PathValue("profile")
	body := "PAID"
	switch profile {
	case "fixed", "slow-body", "streamed":
	case "empty":
		body = ""
	case "utf8":
		body = "café"
	case "slow-headers":
		if !waitForReceipt(r.Context()) {
			return
		}
	default:
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if profile != "streamed" {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.WriteHeader(http.StatusOK)
	if profile == "streamed" {
		if _, err := io.WriteString(w, body[:2]); err != nil {
			return
		}
		body = body[2:]
	}
	// Flush the headers alone or the first two bytes before starting the timer.
	if profile == "slow-body" || profile == "streamed" {
		if http.NewResponseController(w).Flush() != nil || !waitForReceipt(r.Context()) {
			return
		}
	}
	io.WriteString(w, body)
}

func waitForReceipt(ctx context.Context) bool {
	timer := time.NewTimer(400 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func echoLocale(w http.ResponseWriter, r *http.Request) {
	cookies := r.CookiesNamed("locale")
	if len(cookies) != 1 || strings.TrimSpace(cookies[0].Value) == "" {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: "locale", Value: cookies[0].Value, Path: "/",
		Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
	})
	respond(w, http.StatusOK, map[string]string{"status": "OK"})
}

func echoXML(w http.ResponseWriter, r *http.Request) {
	if media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || media != "application/xml" {
		fail(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil || !singleXMLDocument(body) {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	w.Header().Set("Content-Type", "application/xml")
	w.Write(body)
}

// Check the complete token stream without re-encoding the original bytes.
func singleXMLDocument(body []byte) bool {
	d := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))))
	root := false
	depth := 0
	for {
		token, err := d.Token()
		if err != nil {
			return err == io.EOF && root && depth == 0
		}
		switch t := token.(type) {
		case xml.StartElement:
			if depth == 0 && root {
				return false
			}
			root = true
			depth++
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.Trim(t, " \t\r\n")) != 0 {
				return false
			}
		case xml.Directive:
			return false
		}
	}
}
