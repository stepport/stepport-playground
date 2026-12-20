package payments_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPaymentAttachments(t *testing.T) {
	var calls atomic.Int32
	backend := upstream(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method == "GET" {
			fmt.Fprintf(w, `{"id":%q}`, customerID)
			return
		}
		io.WriteString(w, `{"decision":"AUTHORIZED"}`)
	})
	api := newAPI(t, backend, backend)
	created := response(t, api, request("POST", "/payments", payload), 201)
	payment := "/payments/" + created["id"].(string)
	path := payment + "/attachments"

	const media = "multipart/form-data; boundary=synthetic"
	form := func(notes, files []string) string {
		var dst strings.Builder
		writer := multipart.NewWriter(&dst)
		if err := writer.SetBoundary("synthetic"); err != nil {
			t.Fatal(err)
		}
		for _, note := range notes {
			if err := writer.WriteField("note", note); err != nil {
				t.Fatal(err)
			}
		}
		for _, data := range files {
			part, err := writer.CreateFormFile("file", "../../invalid-secret")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = io.WriteString(part, data); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return dst.String()
	}
	notes := []string{"café", "again"}
	files := []string{"\x00\xff\x80\x7f", "", strings.Repeat("x", 65536)}
	envelope := form(notes, files)
	var streamed atomic.Bool
	disconnected := make(chan int, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength == -1 {
			streamed.Store(true)
		}
		if r.Header.Get("X-Disconnect") == "yes" {
			// Observe the handler's error without relying on a broken socket.
			recorder := httptest.NewRecorder()
			api.ServeHTTP(recorder, r)
			disconnected <- recorder.Code
			return
		}
		api.ServeHTTP(w, r)
	}))
	defer server.Close()
	headers := map[string]string{"Content-Type": media}
	// Hide the length so net/http sends a chunked POST.
	stream := func(data string) io.Reader { return struct{ io.Reader }{strings.NewReader(data)} }
	resp := exchange(t, server, "POST", path, stream(envelope), headers, 200)
	raw := readStream(t, resp)
	if !streamed.Load() || strings.Contains(raw, "invalid-secret") || strings.Contains(raw, "café") {
		t.Fatal("expected chunked upload with metadata only")
	}
	var got map[string][]map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	var want []map[string]any
	for _, group := range []struct {
		name, media string
		data        []string
	}{
		{"note", "text/plain", notes}, {"file", "application/octet-stream", files},
	} {
		for _, item := range group.data {
			want = append(want, map[string]any{"name": group.name, "type": group.media, "size": float64(len(item)), "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(item)))})
		}
	}
	if len(got) != 1 || !reflect.DeepEqual(got["parts"], want) {
		t.Fatal("part order, multiplicity, type, size or digest changed")
	}

	response(t, api, request("POST", "/payments/missing/attachments", ""), 404)
	response(t, api, request("POST", path, "{}"), 415)
	for _, tc := range []struct {
		body, content string
		status        int
	}{
		{envelope, "multipart/form-data", 400},
		{envelope, "multipart/form-data; boundary=wrong", 400},
		{strings.ReplaceAll(envelope, "synthetic", "bad@name"), `multipart/form-data; boundary="bad@name"`, 400},
		{envelope[:len(envelope)-30], media, 400},
		{form(notes, nil), media, 400},
		{form(nil, files), media, 400},
		{form([]string{"\xff"}, files), media, 400},
		{strings.Replace(envelope, "application/octet-stream", "image/png", 1), media, 400},
		{strings.Replace(envelope, `name="note"`, `name="other"`, 1), media, 400},
		{strings.Replace(envelope, "Content-Type: application/octet-stream", "Content-Transfer-Encoding: base64", 1), media, 400},
		{form(notes, []string{strings.Repeat("x", 65537)}), media, 413},
		{form(make([]string, 12), []string{""}), media, 413},
		{form(notes, []string{files[2], files[2], files[2], files[2]}), media, 413},
		{envelope + strings.Repeat("x", 262144), media, 413},
	} {
		for _, known := range []bool{true, false} {
			req := request("POST", path, tc.body)
			req.Header.Set("Content-Type", tc.content)
			if !known {
				req.ContentLength = -1
			}
			response(t, api, req, tc.status)
		}
	}
	// A truncated socket upload must release the reader inside a file.
	partial := envelope[:len(envelope)-32768]
	req, err := http.NewRequest("POST", server.URL+path, io.MultiReader(bytes.NewBufferString(partial), brokenUpload{}))
	if err != nil {
		t.Fatal(err)
	}
	req.Header = request("POST", path, "").Header
	req.Header.Set("Content-Type", media)
	req.Header.Set("X-Disconnect", "yes")
	client := server.Client()
	client.Timeout = 3 * time.Second
	if resp, err := client.Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("expected interrupted request")
	}
	select {
	case status := <-disconnected:
		if status != 400 {
			t.Fatal("truncated input accepted")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upload reader still waiting for disconnected writer")
	}
	readStream(t, exchange(t, server, "POST", path, stream(envelope), headers, 200))
	if !reflect.DeepEqual(response(t, api, request("GET", payment, ""), 200), created) || calls.Load() != 2 {
		t.Fatal("upload changed state or contacted dependencies")
	}
}

type brokenUpload struct{}

func (brokenUpload) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
