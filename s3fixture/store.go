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

type reportEvidence struct {
	attempts       int
	fault, outcome string
}

type store struct {
	prefix         string
	secrets        map[string]string
	mu             sync.Mutex
	objects        map[string]object
	writerAttempts int
	reports        map[string]*reportEvidence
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

func (s *store) reportKey(key string) bool {
	name, scoped := strings.CutPrefix(key, s.prefix+"reports/")
	id, json := strings.CutSuffix(name, ".json")
	return scoped && json && reportID.MatchString(id)
}

// Count authenticated PUTs before authorization and preconditions, including
// retries with rejected conditions. Deleting an object does not erase evidence.
func (s *store) countAttempt(bucket, key string) *reportEvidence {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writerAttempts++
	if bucket != "playground-reports" || !s.reportKey(key) {
		return nil
	}
	entry := s.reports[key]
	if entry == nil {
		if len(s.reports) >= maxObjects {
			// Bound memory even across deletes. Never report a false zero.
			s.overflow = true
			return nil
		}
		entry = &reportEvidence{}
		s.reports[key] = entry
	}
	entry.attempts++
	// Consume once, even if the first attempt fails validation. Only the
	// actual write path can confirm which outcome occurred.
	if entry.attempts == 1 && entry.fault != "" {
		entry.outcome = "unexpected"
		return entry
	}
	return nil
}

// A signed setup command selects a fresh, exact key in this store. It
// cannot supply replacement data or overwrite the protected sentinel.
func (s *store) arm(target, mode string) (int, string) {
	if !s.reportKey(target) || (mode != "deny" && mode != "collision" && mode != "lost-ack") {
		return 403, "AccessDenied"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sentinel, ready := s.objects["protected/sentinel"]
	if _, exists := s.objects[target]; !ready || exists || s.reports[target] != nil {
		return 412, "PreconditionFailed"
	}
	if s.overflow || len(s.reports) >= maxObjects || len(s.objects) >= maxObjects {
		return 503, "SlowDown"
	}
	if mode == "collision" {
		// Stored values are immutable. The writer will encounter a real
		// existing object when it checks its If-None-Match precondition.
		s.objects[target] = sentinel
	}
	s.reports[target] = &reportEvidence{fault: mode, outcome: "armed"}
	return 200, ""
}

func (s *store) put(key string, value object, fault *reportEvidence) (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fault != nil && fault.fault == "deny" {
		fault.outcome = "denied"
		return 403, "AccessDenied"
	}
	if _, exists := s.objects[key]; exists {
		if fault != nil && fault.fault == "collision" {
			fault.outcome = "conflict"
		}
		return 412, "PreconditionFailed"
	}
	if len(s.objects) >= maxObjects {
		return 503, "SlowDown"
	}
	s.objects[key] = value
	if fault != nil && fault.fault == "lost-ack" {
		fault.outcome = "lost-ack"
		// Abort after commit, before net/http can send any response.
		panic(http.ErrAbortHandler)
	}
	return 200, ""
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
	var fault *reportEvidence
	if role == "report-writer" && r.Method == "PUT" {
		fault = s.countAttempt(bucket, key)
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
	targets, modes := r.Header.Values("X-Fixture-Report-Key"), r.Header.Values("X-Fixture-Report-Fault")
	matches := r.Header.Values("If-Match")
	if len(targets)+len(modes)+len(matches) != 0 {
		if role != "report-setup" || key != "protected/sentinel" || r.Method != "PUT" || len(body) != 0 ||
			len(targets) != 1 || len(modes) != 1 || len(matches) != 1 || matches[0] != "*" || len(r.Header.Values("If-None-Match")) != 0 {
			reject(w, 403, "AccessDenied")
			return
		}
		if status, code := s.arm(targets[0], modes[0]); code != "" {
			reject(w, status, code)
		} else {
			w.WriteHeader(status)
		}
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
		if status, code := s.put(key, object{body: body, headers: headers}, fault); code != "" {
			reject(w, status, code)
		} else {
			w.WriteHeader(status)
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
				attempts := 0
				if entry := s.reports[s.prefix+"reports/"+ids[0]+".json"]; entry != nil {
					attempts = entry.attempts
					if entry.outcome != "" {
						w.Header().Set("X-Fixture-Report-Outcome", entry.outcome)
					}
				}
				w.Header().Set("X-Fixture-Report-Attempts", strconv.Itoa(attempts))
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
