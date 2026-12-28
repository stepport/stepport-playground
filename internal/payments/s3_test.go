package payments

import (
	"strings"
	"testing"
)

func TestS3Profile(t *testing.T) {
	run := strings.Repeat("0a", 16)
	secret := strings.Repeat("ab", 32)
	local := S3Config{
		Endpoint: "http://s3:9000", Region: "us-east-1", Bucket: "playground-reports",
		Prefix: "runs/" + run + "/", WriterSecret: secret,
	}
	cfg := Config{CustomerURL: "http://customer", BankURL: "http://bank", Token: "test", S3: &local}
	api, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	if api.reports.write != nil || api.writeReplay != nil || api.insertCreation != nil || api.publish != nil {
		t.Fatal("fixture configuration alone must not install a publisher or writer")
	}

	for _, tc := range []struct {
		name    string
		field   *string
		invalid []string
	}{
		{"ENDPOINT", &local.Endpoint, []string{
			"https://s3.amazonaws.com", "http://localhost:9000", "http://s3:9001", "http://s3:9000/",
			"http://invalid-secret@s3:9000", "http://s3:9000?X-Amz-Signature=invalid-secret", "http://s3:9000#fragment",
		}},
		{"REGION", &local.Region, []string{"eu-west-1", "us-east-1 "}},
		{"BUCKET", &local.Bucket, []string{"other", "playground-reports/path", "PLAYGROUND-REPORTS"}},
		{"PREFIX", &local.Prefix, []string{
			"runs/", "runs/*/", "runs/" + run, "/runs/" + run + "/", "runs/" + run[:31] + "/",
			"runs/" + strings.ToUpper(run) + "/", "runs/" + run + "/../", "runs/" + run + "%2F",
		}},
		{"WRITER_SECRET", &local.WriterSecret, []string{secret[:63], secret + "a", strings.ToUpper(secret), "invalid-secret"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := *tc.field
			defer func() { *tc.field = saved }()
			for _, raw := range tc.invalid {
				*tc.field = raw
				handler, err := New(cfg)
				if err == nil {
					handler.Close()
					t.Fatal("expected an invalid configuration")
				}
				if !strings.Contains(err.Error(), "PLAYGROUND_S3_"+tc.name) || strings.Contains(err.Error(), raw) ||
					strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), run) || strings.Contains(err.Error(), "invalid-secret") {
					t.Fatal("expected a redacted configuration error")
				}
			}
		})
	}
}
