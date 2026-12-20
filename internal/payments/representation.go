package payments

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

const (
	fullType      = "application/json"
	summaryType   = "application/vnd.stepport.summary+json"
	allowedOrigin = "https://client.example"
)

// This small Accept profile supports two representations, media ranges
// and quality weights. A more specific range takes priority over a wildcard.
var quality = regexp.MustCompile(`^(0(\.[0-9]{0,3})?|1(\.0{0,3})?)$`)

func selectType(values []string) string {
	if len(values) == 0 {
		return fullType
	}
	weights := map[string]float64{}
	for _, value := range values {
		for item := range strings.SplitSeq(value, ",") {
			media, params, err := mime.ParseMediaType(strings.TrimSpace(item))
			if err != nil {
				continue
			}
			weight := 1.0
			if q, ok := params["q"]; ok {
				if !quality.MatchString(q) {
					continue
				}
				weight, _ = strconv.ParseFloat(q, 64)
				delete(params, "q")
			}
			if len(params) == 0 {
				weights[media] = max(weights[media], weight)
			}
		}
	}
	score := func(media string) float64 {
		for _, key := range []string{media, "application/*", "*/*"} {
			if weight, ok := weights[key]; ok {
				return weight
			}
		}
		return 0
	}
	full, summary := score(fullType), score(summaryType)
	if summary > full {
		return summaryType
	}
	if full > 0 {
		return fullType
	}
	return ""
}

// Only payment values with scalar fields are encoded here. Preserve the
// trailing newline of the existing JSON response in both length and digest.
func representation(p payment, media string) ([]byte, string) {
	var value any = p
	if media == summaryType {
		value = map[string]string{"id": p.ID, "status": p.Status}
	}
	data, _ := json.Marshal(value)
	data = append(data, '\n')
	return data, fmt.Sprintf(`"%x"`, sha256.Sum256(data))
}

// Parse a wildcard or a list of quoted entity tags. Commas are legal
// inside the opaque tag. Validate the entire field even after a match.
var entityTag = regexp.MustCompile(`^(W/)?"[!#-~\x80-\xFF]*"`)

func condition(values []string, tag string, strong bool) (matches, valid bool) {
	field := strings.TrimSpace(strings.Join(values, ","))
	if field == "*" {
		return true, true
	}
	for {
		candidate := entityTag.FindString(field)
		if candidate == "" {
			return false, false
		}
		field = strings.TrimSpace(field[len(candidate):])
		if !strong {
			candidate = strings.TrimPrefix(candidate, "W/")
		}
		matches = matches || candidate == tag
		if field == "" {
			return matches, true
		}
		rest, ok := strings.CutPrefix(field, ",")
		if !ok {
			return false, false
		}
		field = strings.TrimSpace(rest)
	}
}

func (s *Handler) get(w http.ResponseWriter, r *http.Request) {
	p, ok := s.payments.lookup(r.PathValue("id"))
	if !ok {
		fail(w, http.StatusNotFound, "PAYMENT_NOT_FOUND")
		return
	}
	w.Header().Set("Vary", "Accept")
	// Fixed origin for every response. There is no origin reflection or
	// dependency on the requesting Origin in the cache selection.
	w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
	media := selectType(r.Header.Values("Accept"))
	if media == "" {
		fail(w, http.StatusNotAcceptable, "NOT_ACCEPTABLE")
		return
	}
	data, tag := representation(p, media)
	fresh := false
	if values := r.Header.Values("If-None-Match"); len(values) > 0 {
		fresh, ok = condition(values, tag, false)
		if !ok {
			fail(w, http.StatusBadRequest, "INVALID_REQUEST")
			return
		}
	}
	w.Header().Set("ETag", tag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if fresh {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", media)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func preflight(h http.Header) bool {
	if len(h.Values("Origin")) != 1 || h.Get("Origin") != allowedOrigin ||
		len(h.Values("Access-Control-Request-Method")) != 1 || h.Get("Access-Control-Request-Method") != "GET" {
		return false
	}
	for _, value := range h.Values("Access-Control-Request-Headers") {
		for name := range strings.SplitSeq(value, ",") {
			switch http.CanonicalHeaderKey(strings.TrimSpace(name)) {
			case "Authorization", "X-Correlation-Id":
			default:
				return false
			}
		}
	}
	return true
}

// OPTIONS reveals static route metadata only, regardless of payment existence.
func metadata(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Allow", "GET, HEAD, PATCH, DELETE, OPTIONS")
	h.Set("Vary", "Origin, Access-Control-Request-Method, Access-Control-Request-Headers")
	if len(r.Header.Values("Origin"))+len(r.Header.Values("Access-Control-Request-Method"))+len(r.Header.Values("Access-Control-Request-Headers")) > 0 {
		if !preflight(r.Header) {
			fail(w, http.StatusForbidden, "CORS_FORBIDDEN")
			return
		}
		h.Set("Access-Control-Allow-Origin", allowedOrigin)
		h.Set("Access-Control-Allow-Methods", "GET")
		h.Set("Access-Control-Allow-Headers", "Authorization, X-Correlation-ID")
	}
	w.WriteHeader(http.StatusNoContent)
}
