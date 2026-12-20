package payments

import (
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

type exportRow struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Label  string `json:"label"`
}

// A fixed synthetic ledger keeps the export independent of payment creation,
// collection order and the number of payments held by a long-lived instance.
func exportRows(q url.Values) []string {
	data := []exportRow{
		{"pay-1", "AUTHORIZED", "café"},
		{"pay-2", "DECLINED", "a,b"},
		{"pay-3", "AUTHORIZED", `say "hi"`},
	}
	var rows []string
	for _, row := range data {
		if q.Has("status") && row.Status != q.Get("status") {
			continue
		}
		if q.Get("format") == "csv" {
			var line strings.Builder
			writer := csv.NewWriter(&line)
			writer.Write([]string{row.ID, row.Status, row.Label})
			writer.Flush()
			rows = append(rows, line.String())
		} else {
			encoded, _ := json.Marshal(row)
			end := "\n"
			if len(rows) == 0 {
				end = "\r\n"
			}
			rows = append(rows, string(encoded)+end)
		}
	}
	if q.Has("malformed") && len(rows) > 0 {
		last := len(rows) - 1
		rows[last], _, _ = strings.Cut(rows[last], "}")
	}
	return rows
}

func validExport(q url.Values) bool {
	if q.Get("format") != "ndjson" && q.Get("format") != "csv" {
		return false
	}
	for name, fields := range q {
		if len(fields) != 1 {
			return false
		}
		switch name {
		case "format":
		case "gate", "malformed":
			if fields[0] != "true" || (name == "malformed" && q.Get("format") != "ndjson") {
				return false
			}
		case "status":
			if !validFilters(url.Values{name: fields}) {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (s *Handler) export(w http.ResponseWriter, r *http.Request) {
	scope := r.PathValue("scope")
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil || !scopePattern.MatchString(scope) || !validExport(q) {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	rows := exportRows(q)
	var gate chan struct{}
	if q.Has("gate") && len(rows) > 1 {
		streams := &s.streams
		streams.mu.Lock()
		if streams.exports[scope] != nil || streams.stop.Err() != nil {
			streams.mu.Unlock()
			fail(w, http.StatusConflict, "SCOPE_IN_USE")
			return
		}
		gate = make(chan struct{})
		streams.exports[scope] = gate
		streams.mu.Unlock()
		defer func() {
			streams.mu.Lock()
			delete(streams.exports, scope)
			streams.mu.Unlock()
		}()
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Trailer", "X-Record-Count")
	first := ""
	if q.Get("format") == "csv" {
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		first = "id,status,label\n"
	} else {
		w.Header().Set("Content-Type", "application/x-ndjson")
	}
	if len(rows) > 0 {
		first += rows[0]
	}
	if !flushFirst(w, first) {
		return
	}
	if gate != nil {
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}
	if len(rows) > 1 {
		if _, err := io.WriteString(w, strings.Join(rows[1:], "")); err != nil {
			return
		}
	}
	if !q.Has("malformed") {
		w.Header().Set("X-Record-Count", strconv.Itoa(len(rows)))
	}
}

func (s *Handler) finishExport(w http.ResponseWriter, r *http.Request) {
	if !validScope(r) {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	streams := &s.streams
	streams.mu.Lock()
	gate := streams.exports[r.PathValue("scope")]
	if gate != nil {
		select {
		case <-gate:
			gate = nil
		default:
			close(gate)
		}
	}
	streams.mu.Unlock()
	if gate == nil {
		fail(w, http.StatusNotFound, "SCOPE_NOT_FOUND")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
