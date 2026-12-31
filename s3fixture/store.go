package main

import (
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

const (
	maxBody     = 64 << 10
	maxMetadata = 2 << 10
	maxObjects  = 128
)

type object struct {
	body    []byte
	headers http.Header
}

type store struct {
	prefix         string
	secrets        map[string]string
	mu             sync.Mutex
	objects        map[string]object
	writerAttempts int
	reportAttempts map[string]int
	overflow       bool
}

// Error responses contain only fixture constants, never client data.
func reject(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	fmt.Fprintf(w, "<Error><Code>%s</Code><Message>Fixture request rejected</Message></Error>", code)
}

var controlKey = regexp.MustCompile(`^controls/[a-z-]+/reports/[A-Za-z0-9_-]{1,64}\.json$`)
var reportID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Count authenticated PUTs before authorization and preconditions, including
// retries with rejected conditions. Deleting an object does not erase evidence.
func (s *store) countAttempt(bucket, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writerAttempts++
	name, scoped := strings.CutPrefix(key, s.prefix+"reports/")
	id, json := strings.CutSuffix(name, ".json")
	if bucket != "playground-reports" || !scoped || !json || !reportID.MatchString(id) {
		return
	}
	if _, known := s.reportAttempts[id]; !known && len(s.reportAttempts) >= maxObjects {
		// Bound memory even across deletes. Never report a false zero.
		s.overflow = true
		return
	}
	s.reportAttempts[id]++
}

func (s *store) allowed(role, method, key string) bool {
	if key == "protected/sentinel" {
		return role == "report-setup" && (method == "GET" || method == "PUT")
	}
	name, ok := strings.CutPrefix(key, s.prefix)
	if !ok || name == "" {
		return false
	}
	switch role {
	case "report-setup":
		return method == "PUT" && controlKey.MatchString(name)
	case "report-writer":
		return method == "PUT" && strings.HasPrefix(name, "reports/") && name != "reports/"
	case "report-reader":
		return method == "GET"
	case "report-cleanup":
		return method == "DELETE"
	}
	return false
}

func (s *store) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "GET" && r.RequestURI == "/health" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		reject(w, 413, "EntityTooLarge")
		return
	}
	role := s.identity(r, body)
	bucket, key, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if role == "report-writer" && r.Method == "PUT" {
		s.countAttempt(bucket, key)
	}
	operation := map[string]string{"PUT": "PutObject", "GET": "GetObject", "DELETE": "DeleteObject"}[r.Method]
	if role == "" || operation == "" || !ok || (r.URL.RawQuery != "" && r.URL.RawQuery != "x-id="+operation) ||
		r.URL.RawPath != "" || r.Header.Get("X-Amz-Copy-Source") != "" || (r.Method != "PUT" && len(body) != 0) {
		reject(w, 403, "AccessDenied")
		return
	}
	if bucket != "playground-reports" {
		reject(w, 404, "NoSuchBucket")
		return
	}
	for part := range strings.SplitSeq(key, "/") {
		if part == "" || part == "." || part == ".." {
			reject(w, 403, "AccessDenied")
			return
		}
	}
	ids := r.Header.Values("X-Fixture-Report-Id")
	if len(ids) > 0 && (role != "report-setup" || key != "protected/sentinel" || r.Method != "GET" ||
		len(ids) != 1 || !reportID.MatchString(ids[0])) {
		reject(w, 403, "AccessDenied")
		return
	}
	if !s.allowed(role, r.Method, key) {
		reject(w, 403, "AccessDenied")
		return
	}
	switch r.Method {
	case "PUT":
		if r.Header.Get("If-None-Match") != "*" || len(r.Header.Values("If-None-Match")) != 1 {
			reject(w, 403, "AccessDenied")
			return
		}
		headers := make(http.Header)
		headers.Set("Content-Type", r.Header.Get("Content-Type"))
		size := 0
		for name, values := range r.Header {
			if suffix, ok := strings.CutPrefix(name, "X-Amz-Meta-"); ok {
				size += len(suffix) + len(values[0])
				if len(values) != 1 || size > maxMetadata {
					reject(w, 400, "InvalidArgument")
					return
				}
				headers.Set(name, values[0])
			}
		}
		s.mu.Lock()
		_, exists := s.objects[key]
		full := len(s.objects) >= maxObjects
		if !exists && !full {
			s.objects[key] = object{body: body, headers: headers}
		}
		s.mu.Unlock()
		switch {
		case exists:
			reject(w, 412, "PreconditionFailed")
		case full:
			reject(w, 503, "SlowDown")
		default:
			w.WriteHeader(http.StatusOK)
		}
	case "GET":
		s.mu.Lock()
		obj, found := s.objects[key]
		// Expose evidence without granting list or report-read permission.
		if found && role == "report-setup" {
			if len(ids) == 1 {
				if s.overflow {
					s.mu.Unlock()
					reject(w, 503, "SlowDown")
					return
				}
				w.Header().Set("X-Fixture-Report-Attempts", strconv.Itoa(s.reportAttempts[ids[0]]))
			}
			owned := 0
			for name := range s.objects {
				if strings.HasPrefix(name, s.prefix) {
					owned++
				}
			}
			w.Header().Set("X-Fixture-Writer-Attempts", strconv.Itoa(s.writerAttempts))
			w.Header().Set("X-Fixture-Objects", strconv.Itoa(owned))
		}
		s.mu.Unlock()
		if !found {
			reject(w, 404, "NoSuchKey")
			return
		}
		for k, v := range obj.headers {
			w.Header().Set(k, v[0])
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.body)))
		w.WriteHeader(http.StatusOK)
		w.Write(obj.body)
	case "DELETE":
		s.mu.Lock()
		delete(s.objects, key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}
}
