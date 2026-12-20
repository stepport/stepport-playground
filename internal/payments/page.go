package payments

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// The cursor contains the last ID and a per-handler MAC over that ID,
// page size and canonical filters. No list or cursor state is retained.
func (s *Handler) cursor(id, scope string) string {
	sum := hmac.New(sha256.New, s.cursorKey[:])
	sum.Write([]byte(id))
	sum.Write([]byte(scope))
	return base64.RawURLEncoding.EncodeToString(sum.Sum([]byte(id)))
}

func (s *Handler) page(w http.ResponseWriter, q url.Values) {
	limits, cursors := q["limit"], q["cursor"]
	q.Del("limit")
	q.Del("cursor")
	if len(limits) != 1 || len(cursors) > 1 || !validFilters(q) {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	limit, err := strconv.Atoi(limits[0])
	if err != nil || limit < 1 || limit > 50 || strconv.Itoa(limit) != limits[0] {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	slices.Sort(q["status"])
	q["status"] = slices.Compact(q["status"])
	scope := limits[0] + ":" + q.Encode()
	after := ""
	if len(cursors) > 0 {
		token := cursors[0]
		if len(token) != base64.RawURLEncoding.EncodedLen(36+sha256.Size) {
			fail(w, http.StatusBadRequest, "INVALID_CURSOR")
			return
		}
		raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
		if err != nil || len(raw) != 36+sha256.Size || !hmac.Equal([]byte(token), []byte(s.cursor(string(raw[:36]), scope))) {
			fail(w, http.StatusBadRequest, "INVALID_CURSOR")
			return
		}
		after = string(raw[:36])
	}
	items := s.payments.page(q.Get("customerId"), q["status"], after, limit)
	next := ""
	if len(items) > limit {
		items = items[:limit]
		next = s.cursor(items[limit-1].ID, scope)
	}
	respond(w, http.StatusOK, map[string]any{"items": items, "nextCursor": next})
}

// Keep the smallest limit+1 matching IDs beyond the cursor. Each read
// sees a consistent store, but later pages can observe intervening writes.
func (s *store) page(customer string, statuses []string, after string, limit int) []payment {
	result := make([]payment, 0, limit+1)
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, p := range s.entries {
		if p.ID <= after || customer != "" && p.CustomerID != customer || len(statuses) > 0 && !slices.Contains(statuses, p.Status) {
			continue
		}
		i, _ := slices.BinarySearchFunc(result, p.ID, func(x payment, id string) int { return strings.Compare(x.ID, id) })
		if i > limit {
			continue
		}
		if len(result) > limit {
			result = result[:limit]
		}
		result = slices.Insert(result, i, p)
	}
	return result
}
