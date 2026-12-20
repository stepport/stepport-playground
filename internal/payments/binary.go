package payments

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

const binarySize = 2 << 20
const binaryDigest = "91d3beb88a9b2f778a6c44a1c53b63d3c79931845a9aef84b3fb414610bd1938"

var byteRange = regexp.MustCompile(`^bytes=([0-9]*)-([0-9]*)$`)

// Return a half-open interval for exactly one closed, open or suffix range.
func receiptRange(value string) (start, end int, valid bool) {
	parts := byteRange.FindStringSubmatch(value)
	if parts == nil {
		return 0, 0, false
	}
	if parts[1] == "" {
		count, err := strconv.Atoi(parts[2])
		return max(0, binarySize-count), binarySize, err == nil && count > 0
	}
	start, err := strconv.Atoi(parts[1])
	if err != nil || start >= binarySize {
		return 0, 0, false
	}
	if parts[2] == "" {
		return start, binarySize, true
	}
	last, err := strconv.Atoi(parts[2])
	return start, min(last, binarySize-1) + 1, err == nil && last >= start
}

func serveBinary(w http.ResponseWriter, r *http.Request) {
	profile := r.PathValue("profile")
	if (profile != "receipt" && profile != "corrupt") || r.URL.RawQuery != "" || r.URL.ForceQuery {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	h := w.Header()
	h.Set("Vary", "Accept-Encoding")
	h.Set("Accept-Ranges", "bytes")
	start, end, status := 0, binarySize, http.StatusOK
	encode := false
	if ranges := r.Header.Values("Range"); len(ranges) > 0 {
		var valid bool
		start, end, valid = receiptRange(ranges[0])
		if !valid || len(ranges) != 1 || profile == "corrupt" {
			h.Set("Content-Range", fmt.Sprintf("bytes */%d", binarySize))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end-1, binarySize))
		status = http.StatusPartialContent
	} else {
		// The test profile accepts one explicit coding. A corrupt response
		// deliberately forces gzip even when the client disables negotiation.
		switch strings.ToLower(strings.TrimSpace(strings.Join(r.Header.Values("Accept-Encoding"), ","))) {
		case "", "identity", "gzip;q=0":
		case "gzip":
			encode = true
		default:
			fail(w, http.StatusNotAcceptable, "UNSUPPORTED_ENCODING")
			return
		}
		if profile == "corrupt" {
			encode = true
		}
	}
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", `attachment; filename="receipt.bin"`)
	h.Set("X-Receipt-SHA256", binaryDigest)
	if encode {
		h.Set("Content-Encoding", "gzip")
	} else {
		h.Set("Content-Length", strconv.Itoa(end-start))
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}

	var dst io.Writer = w
	var gz *gzip.Writer
	if encode {
		gz = gzip.NewWriter(w)
		dst = gz
	}
	// The block is a multiple of the period. Reuse it at every offset.
	block := make([]byte, 32<<10)
	for i := range block {
		block[i] = byte(start + i)
	}
	for left := end - start; left > 0; left -= len(block) {
		if r.Context().Err() != nil {
			return
		}
		if _, err := dst.Write(block[:min(left, len(block))]); err != nil {
			return
		}
	}
	if gz != nil {
		if profile == "corrupt" {
			// Intentionally omit the final block and footer.
			gz.Flush()
			return
		}
		gz.Close()
	}
}
