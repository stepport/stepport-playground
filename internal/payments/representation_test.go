package payments_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

const summaryMedia = "application/vnd.stepport.summary+json"

func TestPaymentRepresentations(t *testing.T) {
	api, calls := decisionAPI(t)
	server := httptest.NewServer(api)
	defer server.Close()
	created := response(t, api, request("POST", "/payments", payload), 201)
	path := "/payments/" + created["id"].(string)
	var full, summary string
	for _, tc := range []struct{ accept, media string }{
		{"application/json", "application/json"},
		{"*/*", "application/json"},
		{"application/*", "application/json"},
		{"application/json;q=0.6, " + summaryMedia, summaryMedia},
		{"*/*;q=0.8, application/json;q=0", summaryMedia},
		{summaryMedia + ";q=0.2, application/json", "application/json"},
	} {
		res := exchange(t, server, "GET", path, nil, map[string]string{"Accept": tc.accept}, 200)
		raw := readStream(t, res)
		tag := res.Header.Get("ETag")
		if res.Header.Get("Vary") != "Accept" || res.Header.Get("Content-Type") != tc.media ||
			res.Header.Get("Cache-Control") != "private, no-cache" || res.ContentLength != int64(len(raw)) ||
			tag != fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(raw))) {
			t.Fatal("invalid representation metadata")
		}
		var body map[string]any
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.UseNumber()
		if dec.Decode(&body) != nil {
			t.Fatal("bad response JSON")
		}
		if tc.media == summaryMedia {
			summary = tag
			if !reflect.DeepEqual(body, map[string]any{"id": created["id"], "status": "AUTHORIZED"}) {
				t.Fatal("unexpected summary")
			}
		} else {
			full = tag
			if !reflect.DeepEqual(body, created) {
				t.Fatal("full response differs from creation")
			}
		}
		head := exchange(t, server, "HEAD", path, nil, map[string]string{"Accept": tc.accept}, 200)
		if readStream(t, head) != "" || head.ContentLength != int64(len(raw)) || head.Header.Get("ETag") != tag ||
			head.Header.Get("Content-Type") != tc.media || head.Header.Get("Cache-Control") != "private, no-cache" {
			t.Fatal("HEAD must return GET metadata without a body")
		}
		for _, value := range []string{tag, "*", "W/" + tag, `"other,tag", ` + tag} {
			cached := exchange(t, server, "GET", path, nil, map[string]string{"Accept": tc.accept, "If-None-Match": value}, 304)
			if readStream(t, cached) != "" || cached.Header.Get("Vary") != "Accept" ||
				cached.Header.Get("ETag") != tag || cached.Header.Get("Cache-Control") != "private, no-cache" {
				t.Fatal("incorrect revalidation")
			}
		}
	}
	if full == summary {
		t.Fatal("shared validator across representations")
	}
	readStream(t, exchange(t, server, "GET", path, nil, map[string]string{"If-None-Match": summary}, 200))
	for _, value := range []string{"text/plain", "application/json;q=0, */*;q=0", "application/json;q=2"} {
		res := exchange(t, server, "GET", path, nil, map[string]string{"Accept": value}, 406)
		if res.Header.Get("Vary") != "Accept" || readStream(t, res) != "{\"code\":\"NOT_ACCEPTABLE\"}\n" {
			t.Fatal("invalid negotiation failure")
		}
	}
	for _, value := range []string{"", "weak", full + ",", `"broken`, full + ", *"} {
		readStream(t, exchange(t, server, "GET", path, nil, map[string]string{"If-None-Match": value}, 400))
	}
	readStream(t, exchange(t, server, "PATCH", path, strings.NewReader(payload), map[string]string{"Content-Type": "text/plain"}, 415))
	for _, method := range []string{"GET", "PATCH", "HEAD"} {
		r := request(method, path, "")
		r.Header.Del("Authorization")
		response(t, api, r, 401)
	}
	if calls.Load() != 2 {
		t.Fatal("metadata or negotiation made upstream calls")
	}
}

func TestConditionalUpdateRace(t *testing.T) {
	api, calls := decisionAPI(t)
	create := func() map[string]any {
		r := request("POST", "/payments", payload)
		r.Header.Set("Idempotency-Key", "race")
		return response(t, api, r, 201)
	}
	original := create()
	path := "/payments/" + original["id"].(string)
	read := func(old string) (map[string]any, string) {
		w := httptest.NewRecorder()
		r := request("GET", path, "")
		if old != "" {
			r.Header.Set("If-None-Match", old)
		}
		api.ServeHTTP(w, r)
		var p map[string]any
		tag := w.Header().Get("ETag")
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &p) != nil || tag == "" || tag == old {
			t.Fatal("expected fresh representation")
		}
		return p, tag
	}
	_, tag := read("")
	patch := func(text, validator string) *http.Request {
		r := request("PATCH", path, `{"description":"`+text+`"}`)
		r.Header.Set("If-Match", validator)
		return r
	}
	response(t, api, patch("bad", "invalid"), 400)
	response(t, api, patch("weak", "W/"+tag), 412)
	response(t, api, patch("unknown", `"unknown"`), 412)
	var group sync.WaitGroup
	gate := make(chan struct{})
	replies := [2]*httptest.ResponseRecorder{httptest.NewRecorder(), httptest.NewRecorder()}
	texts := []string{"first", "second"}
	for i, w := range replies {
		group.Go(func() { <-gate; api.ServeHTTP(w, patch(texts[i], tag)) })
	}
	close(gate)
	group.Wait()
	winner := 0
	if replies[1].Code == 200 {
		winner = 1
	}
	if replies[winner].Code != 200 || replies[1-winner].Code != 412 ||
		replies[1-winner].Body.String() != "{\"code\":\"PRECONDITION_FAILED\"}\n" {
		t.Fatal("expected exactly one conditional update")
	}
	response(t, api, patch("stale", tag), 412)
	p, updated := read(tag)
	if p["description"] != texts[winner] || replies[winner].Header().Get("ETag") != updated {
		t.Fatal("winner lost")
	}
	if !reflect.DeepEqual(create(), original) {
		t.Fatal("replay replaced the original creation")
	}
	response(t, api, request("POST", path+"/refund", ""), 200)
	p, refunded := read(updated)
	if p["status"] != "REFUNDED" {
		t.Fatal("refund invisible")
	}
	response(t, api, patch("before refund", updated), 412)
	response(t, api, patch("current", `"other", `+refunded), 200)
	response(t, api, patch("wildcard", "*"), 200)
	response(t, api, request("PATCH", path, `{"description":"unconditional"}`), 200)
	w := httptest.NewRecorder()
	api.ServeHTTP(w, request("DELETE", path, ""))
	if w.Code != 204 {
		t.Fatal("delete failed")
	}
	response(t, api, patch("deleted", "*"), 404)
	if calls.Load() != 2 {
		t.Fatal("an update or replay called a dependency")
	}
}

func TestPaymentPreflight(t *testing.T) {
	api, calls := decisionAPI(t)
	const origin = "https://client.example"
	const path = "/payments/unknown"
	for _, tc := range []struct {
		origin, method, headers string
		want                    int
	}{
		{"", "", "", 204},
		{origin, "GET", "", 204},
		{origin, "GET", "authorization, X-Correlation-ID", 204},
		{"https://other.example", "GET", "", 403},
		{origin, "PATCH", "", 403},
		{origin, "GET", "unsafe", 403},
		{"", "GET", "", 403},
	} {
		r := httptest.NewRequest("OPTIONS", path, nil)
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if tc.method != "" {
			r.Header.Set("Access-Control-Request-Method", tc.method)
		}
		if tc.headers != "" {
			r.Header.Set("Access-Control-Request-Headers", tc.headers)
		}
		w := httptest.NewRecorder()
		api.ServeHTTP(w, r)
		if w.Code != tc.want || w.Header().Get("Allow") != "GET, HEAD, PATCH, DELETE, OPTIONS" {
			t.Fatal("unexpected metadata status or methods")
		}
		if w.Code == 204 && w.Body.Len() != 0 {
			t.Fatal("metadata body must be empty")
		}
		if tc.method != "" && tc.want == 204 {
			if w.Header().Get("Access-Control-Allow-Origin") != origin || w.Header().Get("Access-Control-Allow-Methods") != "GET" ||
				w.Header().Get("Access-Control-Allow-Headers") != "Authorization, X-Correlation-ID" {
				t.Fatal("missing access policy")
			}
		} else if w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("unexpected access grant")
		}
	}
	if calls.Load() != 0 || len(listIDs(t, api, "")) != 0 {
		t.Fatal("metadata changed payment state")
	}
}
