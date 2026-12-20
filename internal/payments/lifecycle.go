package payments

import (
	"net/http"
	"net/url"
	"strings"
)

func (s *Handler) list(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err == nil && (q.Has("cursor") || q.Has("limit")) {
		s.page(w, q)
		return
	}
	if err != nil || !validFilters(q) {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	respond(w, http.StatusOK, s.payments.list(q.Get("customerId"), q["status"]))
}

func validFilters(q url.Values) bool {
	for key, values := range q {
		switch key {
		case "customerId":
			if len(values) != 1 || !customerID.MatchString(values[0]) {
				return false
			}
		case "status":
			for _, status := range values {
				if status != "AUTHORIZED" && status != "DECLINED" && status != "REFUNDED" {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

func (s *Handler) update(w http.ResponseWriter, r *http.Request) {
	var patch struct {
		Description string `json:"description"`
	}
	if !decodeRequest(w, r, &patch) {
		return
	}
	if strings.TrimSpace(patch.Description) == "" {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	p, code := s.payments.describe(r.PathValue("id"), patch.Description, r.Header.Values("If-Match"))
	switch code {
	case "PAYMENT_NOT_FOUND":
		fail(w, http.StatusNotFound, code)
	case "INVALID_REQUEST":
		fail(w, http.StatusBadRequest, code)
	case "PRECONDITION_FAILED":
		fail(w, http.StatusPreconditionFailed, code)
	default:
		_, tag := representation(p, fullType)
		w.Header().Set("ETag", tag)
		w.Header().Set("Cache-Control", "private, no-cache")
		respond(w, http.StatusOK, p)
	}
}

func (s *Handler) refund(w http.ResponseWriter, r *http.Request) {
	p, code := s.payments.refund(r.PathValue("id"))
	switch code {
	case "PAYMENT_NOT_FOUND":
		fail(w, http.StatusNotFound, code)
	case "":
		respond(w, http.StatusOK, p)
	default:
		fail(w, http.StatusConflict, code)
	}
}

func (s *Handler) remove(w http.ResponseWriter, r *http.Request) {
	if !s.payments.remove(r.PathValue("id")) {
		fail(w, http.StatusNotFound, "PAYMENT_NOT_FOUND")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
