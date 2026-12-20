package payments

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"unicode/utf8"
)

const (
	uploadLimit = 256 << 10
	partLimit   = 12
)

var errPartLimit = errors.New("too many or oversized parts")

type partReceipt struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	Size   int    `json:"size"`
	SHA256 string `json:"sha256"`
}

func (s *Handler) attachments(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.payments.lookup(r.PathValue("id")); !ok {
		fail(w, http.StatusNotFound, "PAYMENT_NOT_FOUND")
		return
	}
	media, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || len(r.Header.Values("Content-Type")) != 1 || media != "multipart/form-data" {
		fail(w, http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE")
		return
	}
	boundary := params["boundary"]
	// Reader accepts arbitrary delimiter strings. Apply the standard
	// writer's MIME alphabet and length checks before accepting one.
	if multipart.NewWriter(io.Discard).SetBoundary(boundary) != nil {
		fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		return
	}
	if r.ContentLength > uploadLimit {
		fail(w, http.StatusRequestEntityTooLarge, "UPLOAD_TOO_LARGE")
		return
	}
	// Count all envelope bytes, even on unknown-length requests. Reading
	// parts directly avoids spooling to disk and keeps filenames inert.
	body := http.MaxBytesReader(w, r.Body, uploadLimit)
	parts, err := readAttachments(body, boundary)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || errors.Is(err, errPartLimit) {
			fail(w, http.StatusRequestEntityTooLarge, "UPLOAD_TOO_LARGE")
		} else {
			fail(w, http.StatusBadRequest, "INVALID_REQUEST")
		}
		return
	}
	respond(w, http.StatusOK, map[string][]partReceipt{"parts": parts})
}

func readAttachments(body io.Reader, boundary string) ([]partReceipt, error) {
	reader := multipart.NewReader(body, boundary)
	var parts []partReceipt
	var note, file bool
	for {
		part, err := reader.NextRawPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if len(parts) == partLimit {
			return nil, errPartLimit
		}
		meta, err := inspectPart(part)
		if err != nil {
			return nil, err
		}
		parts = append(parts, meta)
		note = note || meta.Name == "note"
		file = file || meta.Name == "file"
	}
	// Consume any MIME epilogue through the same aggregate limit.
	if _, err := io.Copy(io.Discard, body); err != nil {
		return nil, err
	}
	if !note || !file {
		return nil, errors.New("required fields missing")
	}
	return parts, nil
}

func inspectPart(part *multipart.Part) (partReceipt, error) {
	h := part.Header
	kind, params, err := mime.ParseMediaType(h.Get("Content-Disposition"))
	if err != nil || kind != "form-data" || len(h.Values("Content-Disposition")) != 1 ||
		len(h.Values("Content-Type")) > 1 || len(h.Values("Content-Transfer-Encoding")) != 0 {
		return partReceipt{}, errors.New("invalid part headers")
	}
	name := params["name"]
	filename, hasFilename := params["filename"]
	media, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	if name == "note" && len(h.Values("Content-Type")) == 0 {
		media, err = "text/plain", nil
	}
	text := name == "note" && !hasFilename && media == "text/plain"
	binary := name == "file" && filename != "" && (media == "text/plain" || media == "application/octet-stream")
	if err != nil || (!text && !binary) {
		return partReceipt{}, errors.New("invalid part metadata")
	}

	data, err := io.ReadAll(io.LimitReader(part, maxBody+1))
	if err != nil {
		return partReceipt{}, err
	}
	if len(data) > maxBody {
		return partReceipt{}, errPartLimit
	}
	if text && !utf8.Valid(data) {
		return partReceipt{}, errors.New("invalid text")
	}
	digest := sha256.Sum256(data)
	return partReceipt{Name: name, Type: media, Size: len(data), SHA256: hex.EncodeToString(digest[:])}, nil
}
