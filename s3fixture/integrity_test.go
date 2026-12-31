package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"testing"
)

// The reference client knows the submitted ID and the decisions in the
// snapshot. It does not use the service encoder, ETag or provider checksums.
type reportObject struct {
	body, mediaType string
	metadata        map[string]string
}

func expectedReport(id string, count int) reportObject {
	return reportObject{
		body:      fmt.Sprintf(`{"id":"%s","status":"COMPLETED","count":%d}`, id, count),
		mediaType: "application/json",
		metadata:  map[string]string{"report-id": id, "report-version": "1"},
	}
}

// Track independent failures so a check that rejects every control for
// the wrong reason cannot pass. No field contains data from the response.
type differences struct {
	mediaType, metadata, length, digest, bytes, fields bool
}

func compareReport(got reportObject, id string, count int) differences {
	want := expectedReport(id, count)
	var fields struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Count  *int   `json:"count"`
	}
	err := json.Unmarshal([]byte(got.body), &fields)
	return differences{
		mediaType: got.mediaType != want.mediaType,
		metadata:  !maps.Equal(got.metadata, want.metadata),
		length:    len(got.body) != len(want.body),
		digest:    sha256.Sum256([]byte(got.body)) != sha256.Sum256([]byte(want.body)),
		bytes:     got.body != want.body,
		fields: err != nil || fields.ID != id || fields.Status != "COMPLETED" ||
			fields.Count == nil || *fields.Count != count,
	}
}

func TestReportVectors(t *testing.T) {
	data, err := os.ReadFile("../contracts/s3-examples.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors struct {
		Reports []struct {
			Name, ReportID, ContentType, Body, SHA256 string
			Count, Size                               int
			Metadata                                  map[string]string
		}
	}
	if json.Unmarshal(data, &vectors) != nil || len(vectors.Reports) != 3 {
		t.Fatal("expected three report vectors")
	}
	for i, count := range []int{0, 2, 3} {
		v := vectors.Reports[i]
		got := reportObject{v.Body, v.ContentType, v.Metadata}
		want := expectedReport(v.ReportID, count)
		if v.Count != count || v.Size != len(want.body) || v.SHA256 != fmt.Sprintf("%x", sha256.Sum256([]byte(want.body))) ||
			compareReport(got, v.ReportID, count) != (differences{}) {
			t.Fatalf("report vector %d differs from the independent expectation", i)
		}
		if compareReport(got, vectors.Reports[(i+1)%3].ReportID, count) == (differences{}) {
			t.Fatal("accepted a valid report for another job")
		}
	}
}

func TestReportFields(t *testing.T) {
	for _, suffix := range []string{``, `,"count":null`, `,"count":"0"`, `,"count":0.0`, `,"count":0}{}`} {
		got := expectedReport("test", 0)
		got.body = `{"id":"test","status":"COMPLETED"` + suffix + "}"
		if !compareReport(got, "test", 0).fields {
			t.Fatal("accepted missing, mistyped or malformed count")
		}
	}
}
