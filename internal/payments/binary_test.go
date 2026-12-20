package payments_test

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestBinaryTransfer(t *testing.T) {
	const path = "/test/binary/receipt"
	const size = 2097152
	want := make([]byte, size)
	for i := range want {
		want[i] = byte(i % 256)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(want))
	server := httptest.NewServer(transportAPI(t))
	defer server.Close()
	for _, encoding := range []string{"identity", "gzip", "gzip;q=0", ""} {
		headers := map[string]string{}
		if encoding != "" {
			headers["Accept-Encoding"] = encoding
		}
		resp := exchange(t, server, "GET", path, nil, headers, 200)
		defer resp.Body.Close()
		if resp.Header.Get("Content-Type") != "application/octet-stream" ||
			resp.Header.Get("Content-Disposition") != `attachment; filename="receipt.bin"` ||
			resp.Header.Get("X-Receipt-SHA256") != digest || resp.Header.Get("Vary") != "Accept-Encoding" {
			t.Fatal("wrong representation metadata")
		}
		var body io.Reader = resp.Body
		switch encoding {
		case "gzip":
			if resp.Header.Get("Content-Encoding") != "gzip" {
				t.Fatal("wrong encoding")
			}
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 65537))
			if err != nil || len(raw) > 65536 {
				t.Fatal("unexpected encoded size")
			}
			t.Logf("gzip bytes %d sha256 %x", len(raw), sha256.Sum256(raw))
			reader, err := gzip.NewReader(bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			body = reader
		case "":
			if !resp.Uncompressed || resp.ContentLength != -1 {
				t.Fatal("expected transparent decompression")
			}
		default:
			if resp.ContentLength != size || resp.Header.Get("Content-Encoding") != "" {
				t.Fatal("expected identity bytes")
			}
		}
		data, err := io.ReadAll(io.LimitReader(body, size+1))
		if err != nil || !bytes.Equal(data, want) {
			t.Fatal("wrong decoded bytes or size")
		}
	}
	resp := exchange(t, server, "GET", "/test/binary/corrupt", nil, nil, 200)
	defer resp.Body.Close()
	n, err := io.Copy(io.Discard, io.LimitReader(resp.Body, size+1))
	if !errors.Is(err, io.ErrUnexpectedEOF) || n != size {
		t.Fatalf("expected a truncated gzip trailer after %d decoded bytes, got %d, %v", size, n, err)
	}
	small := exchange(t, server, "GET", path, nil, nil, 200)
	defer small.Body.Close()
	if n, err := io.Copy(io.Discard, io.LimitReader(small.Body, size/2+1)); err != nil || n != size/2+1 {
		t.Fatal("expected over-limit expansion")
	}
	small.Body.Close()
}

func TestSingleRanges(t *testing.T) {
	const path = "/test/binary/receipt"
	server := httptest.NewServer(transportAPI(t))
	defer server.Close()
	var digest = sha256.New()
	for _, tc := range []struct {
		value       string
		first, last int
	}{
		{"0-776", 0, 776}, {"777-2097087", 777, 2097087}, {"-64", 2097088, 2097151},
		{"2097151-", 2097151, 2097151}, {"2097149-2097188", 2097149, 2097151},
	} {
		resp := exchange(t, server, "GET", path, nil, map[string]string{"Range": "bytes=" + tc.value, "Accept-Encoding": "gzip"}, 206)
		defer resp.Body.Close()
		length := tc.last - tc.first + 1
		if resp.Header.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/2097152", tc.first, tc.last) ||
			resp.Header.Get("Content-Length") != strconv.Itoa(length) ||
			resp.Header.Get("Content-Encoding") != "" || resp.Header.Get("Accept-Ranges") != "bytes" {
			t.Fatal("wrong range metadata")
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, int64(length+1)))
		if err != nil || len(data) != length {
			t.Fatal("wrong range length")
		}
		for i, b := range data {
			if b != byte(tc.first+i) {
				t.Fatal("unexpected range bytes")
			}
		}
		digest.Write(data)
		if tc.value == "-64" && fmt.Sprintf("%x", digest.Sum(nil)) != "91d3beb88a9b2f778a6c44a1c53b63d3c79931845a9aef84b3fb414610bd1938" {
			t.Fatal("reassembled digest mismatch")
		}
	}
	for _, value := range []string{"bytes=2097152-", "bytes=-0", "bytes=3-2", "bytes=0-1,4-5", "bad", "bytes=0-18446744073709551616"} {
		resp := exchange(t, server, "GET", path, nil, map[string]string{"Range": value}, 416)
		if resp.Header.Get("Content-Range") != "bytes */2097152" || readStream(t, resp) != "" {
			t.Errorf("incorrect rejection for %s", value)
		}
	}
	readStream(t, exchange(t, server, "GET", path, nil, map[string]string{"Accept-Encoding": "br"}, 406))
	readStream(t, exchange(t, server, "GET", path+"?bytes=1", nil, nil, 400))
}

type pausedReceipt struct {
	http.ResponseWriter
	r     *http.Request
	count int
}

func (p *pausedReceipt) Write(data []byte) (int, error) {
	n, err := p.ResponseWriter.Write(data)
	p.count += n
	if p.count == 1<<20 {
		select {
		case <-p.r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}
	return n, err
}

func TestCancelBinaryReceipt(t *testing.T) {
	api := transportAPI(t)
	count := make(chan int, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writer := &pausedReceipt{ResponseWriter: w, r: r}
		api.ServeHTTP(writer, r)
		count <- writer.count
	}))
	defer server.Close()
	resp := exchange(t, server, "GET", "/test/binary/receipt", nil, map[string]string{"Accept-Encoding": "identity"}, 200)
	defer resp.Body.Close()
	if _, err := io.CopyN(io.Discard, resp.Body, (1<<20)-8192); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	select {
	case n := <-count:
		if n != 1<<20 {
			t.Errorf("unexpected cancellation point %d", n)
		}
	case <-time.After(time.Second):
		t.Fatal("transfer did not stop")
	}
}
