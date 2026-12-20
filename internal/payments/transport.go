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
	mux.HandleFunc("GET /test/binary/{profile}", s.protect(serveBinary))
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
	const pause = 400 * time.Millisecond
	switch profile {
	case "fixed", "slow-body", "streamed":
	case "empty":
		body = ""
	case "utf8":
		body = "café"
	case "slow-headers":
		if !waitForReceipt(r.Context(), pause) {
			return
		}
	case "disconnect", "truncated", "stall-headers", "stall-body", "stall-prefix":
		serveInterruptedReceipt(w, r, profile)
		return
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
		if http.NewResponseController(w).Flush() != nil || !waitForReceipt(r.Context(), pause) {
			return
		}
	}
	io.WriteString(w, body)
}

// Keep deliberate connection failures confined to the authenticated test route.
// HTTP/1.1 defines a short read by the declared length. HEAD has no such body.
func serveInterruptedReceipt(w http.ResponseWriter, r *http.Request, profile string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		fail(w, http.StatusMethodNotAllowed, "INVALID_REQUEST")
		return
	}
	if r.ProtoMajor != 1 || r.ProtoMinor != 1 {
		fail(w, http.StatusHTTPVersionNotSupported, "INVALID_REQUEST")
		return
	}
	const pause = 2 * time.Second
	switch profile {
	case "disconnect":
		// net/http closes the connection before sending any headers.
		panic(http.ErrAbortHandler)
	case "truncated":
		w.Header().Set("Connection", "close")
	case "stall-headers":
		if !waitForReceipt(r.Context(), pause) {
			return
		}
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", "4")
	w.WriteHeader(http.StatusOK)
	switch profile {
	case "truncated":
		io.WriteString(w, "PA")
	case "stall-headers":
		io.WriteString(w, "PAID")
	default:
		remaining := "PAID"
		if profile == "stall-prefix" {
			if _, err := io.WriteString(w, "PA"); err != nil {
				return
			}
			remaining = "ID"
		}
		if http.NewResponseController(w).Flush() == nil && waitForReceipt(r.Context(), pause) {
			io.WriteString(w, remaining)
		}
	}
}

func waitForReceipt(ctx context.Context, pause time.Duration) bool {
	timer := time.NewTimer(pause)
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
