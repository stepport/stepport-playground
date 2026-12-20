package payments_test

import (
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestPaymentPages(t *testing.T) {
	api, calls := decisionAPI(t)
	query := func(raw string) (ids []string, next string) {
		t.Helper()
		w := httptest.NewRecorder()
		api.ServeHTTP(w, request("GET", "/payments?"+raw, ""))
		var page struct {
			Items []struct{ ID string }
			Next  *string `json:"nextCursor"`
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &page) != nil || page.Items == nil || page.Next == nil {
			t.Errorf("invalid page envelope")
			return nil, ""
		}
		for _, item := range page.Items {
			ids = append(ids, item.ID)
		}
		return ids, *page.Next
	}
	const filters = "limit=2&customerId=" + customerID + "&status=AUTHORIZED&status=DECLINED"
	if ids, next := query(filters); len(ids) != 0 || next != "" {
		t.Fatal("empty result with cursor")
	}
	add := func(data string) string {
		return response(t, api, request("POST", "/payments", data), 201)["id"].(string)
	}
	wanted := []string{add(payload)}
	if ids, next := query(filters); !slices.Equal(ids, wanted) || next != "" {
		t.Fatal("single result with cursor")
	}
	for i := range 6 {
		data := payload
		if i%2 == 0 {
			data = strings.Replace(data, "1250", "9999", 1)
		}
		wanted = append(wanted, add(data))
	}
	slices.Sort(wanted)
	other := add(strings.Replace(payload, customerID, traceID, 1))
	refunded := add(payload)
	response(t, api, request("POST", "/payments/"+refunded+"/refund", ""), 200)
	var group sync.WaitGroup
	for range 4 {
		group.Go(func() {
			var ids []string
			q := filters
			for page := 0; page < 4; page++ {
				current, next := query(q)
				if len(current) != min(2, len(wanted)-page*2) || (next == "") != (page == 3) {
					t.Error("wrong page size or end marker")
					return
				}
				ids = append(ids, current...)
				q = "limit=2&status=DECLINED&status=AUTHORIZED&customerId=" + customerID + "&cursor=" + next
			}
			if !slices.Equal(ids, wanted) {
				t.Error("lost, repeated or misordered payments")
			}
		})
		group.Go(func() {
			if ids, next := query("limit=1&customerId=" + traceID); len(ids) != 1 || ids[0] != other || next != "" {
				t.Error("filters leaked")
			}
		})
	}
	group.Wait()
	if calls.Load() != 18 || len(listIDs(t, api, "")) != 9 {
		t.Fatal("paging changed state or contacted a dependency")
	}
	_, next := query(filters)
	for _, q := range []string{
		"limit=0", "limit=51", "limit=01", "limit=1&limit=1", "limit=1&cursor=x", "limit=1&cursor=", "cursor=" + next,
		filters + "&cursor=" + next + "&cursor=" + next, filters + "&cursor=" + strings.Repeat("X", len(next)),
		"limit=2&cursor=" + next, "limit=2&customerId=" + traceID + "&cursor=" + next,
		strings.Replace(filters, "limit=2", "limit=3", 1) + "&cursor=" + next,
	} {
		response(t, api, request("GET", "/payments?"+q, ""), 400)
	}
	isolated, _ := decisionAPI(t)
	response(t, isolated, request("GET", "/payments?"+filters+"&cursor="+next, ""), 400)
	// The token still advances past a removed boundary. New IDs only
	// appear if they sort after it.
	w := httptest.NewRecorder()
	api.ServeHTTP(w, request("DELETE", "/payments/"+wanted[1], ""))
	newID := add(payload)
	remain := wanted[2:]
	if newID > wanted[1] {
		remain = append(remain, newID)
		slices.Sort(remain)
	}
	ids, _ := query(filters + "&cursor=" + next)
	if !slices.Equal(ids, remain[:2]) {
		t.Error("cursor shifted after a write")
	}
}
