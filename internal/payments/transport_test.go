package payments_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func transportAPI(t *testing.T) http.Handler {
	t.Helper()
	forbidden := upstream(t, func(http.ResponseWriter, *http.Request) {
		t.Error("test route contacted a payment dependency")
	})
	return newAPI(t, forbidden, forbidden)
}

func TestTransportRoutes(t *testing.T) {
	api := transportAPI(t)
	for _, route := range []struct{ method, path string }{
		{"GET", "/test/cookies"}, {"GET", "/test/redirect"}, {"POST", "/test/xml"},
	} {
		r := request(route.method, route.path, "")
		r.Header.Del("Authorization")
		response(t, api, r, 401)
		r = request(route.method, route.path, "")
		r.Header.Del("X-Correlation-ID")
		if got := response(t, api, r, 400); got["code"] != "MISSING_CORRELATION_ID" {
			t.Errorf("%s did not require correlation", route.path)
		}
	}

	r := request("GET", "/test/cookies", "")
	r.Header.Set("Cookie", "other=private; locale=pt-BR")
	w := httptest.NewRecorder()
	api.ServeHTTP(w, r)
	cookies := w.Result().Cookies()
	if w.Code != 200 || len(cookies) != 1 || cookies[0].Name != "locale" || cookies[0].Value != "pt-BR" {
		t.Fatal("expected only the locale cookie")
	}
	if !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
		t.Error("expected Secure, HttpOnly and SameSite=Lax on the locale cookie")
	}
	for _, cookie := range []string{"", "locale=", "locale=en; locale=pt-BR"} {
		r := request("GET", "/test/cookies", "")
		r.Header.Set("Cookie", cookie)
		if got := response(t, api, r, 400); got["code"] != "INVALID_REQUEST" {
			t.Errorf("missing or ambiguous locale: %v", got)
		}
	}

	w = httptest.NewRecorder()
	api.ServeHTTP(w, request("GET", "/test/redirect?target=/other", ""))
	if w.Code != 302 || w.Header().Get("Location") != "/health" || w.Header().Get("X-Correlation-ID") != traceID {
		t.Error("expected a fixed redirect to /health and a correlation ID")
	}
}

func TestXMLTransport(t *testing.T) {
	api := transportAPI(t)
	const receipt = "<?xml version=\"1.0\"?>\n<receipt><reference>A &amp; B</reference></receipt>\n"
	full := receipt + strings.Repeat(" ", (64<<10)-len(receipt))
	r := request("POST", "/test/xml", full)
	r.Header.Set("Content-Type", "application/xml; charset=utf-8")
	w := httptest.NewRecorder()
	api.ServeHTTP(w, r)
	if w.Code != 200 || w.Header().Get("Content-Type") != "application/xml" || w.Body.String() != full {
		t.Error("the XML response must preserve all original bytes")
	}
	if got := response(t, api, request("POST", "/test/xml", receipt), 415); got["code"] != "UNSUPPORTED_MEDIA_TYPE" {
		t.Errorf("unexpected media type error: %v", got)
	}
	for _, body := range []string{"", "  ", "<a>", "<a></b>", "<a/><b/>", "<!DOCTYPE a><a/>", "<a/>extra", full + " "} {
		r := request("POST", "/test/xml", body)
		r.Header.Set("Content-Type", "application/xml")
		if got := response(t, api, r, 400); got["code"] != "INVALID_REQUEST" {
			t.Errorf("unexpected XML error: %v", got)
		}
	}
}
