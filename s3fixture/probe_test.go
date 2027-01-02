//go:build s3profile

package main

import (
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/logging"
	"github.com/aws/smithy-go/middleware"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

const (
	probeBucket   = "playground-reports"
	probeDeadline = 500 * time.Millisecond
)

// Even an unexpected endpoint resolution or redirect must never send
// credentials off the published local port.
func localClient(t *testing.T, endpoint string, timeout time.Duration) *http.Client {
	t.Helper()
	addr, err := netip.ParseAddrPort(strings.TrimPrefix(endpoint, "http://"))
	if err != nil || addr.Addr() != netip.MustParseAddr("127.0.0.1") || addr.Port() == 0 || endpoint != "http://"+addr.String() {
		t.Fatal("expected an explicit IPv4 loopback endpoint")
	}
	transport := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != addr.String() {
				return nil, errors.New("unexpected destination")
			}
			return (&net.Dialer{}).DialContext(ctx, network, address)
		},
	}
	return &http.Client{
		Transport:     transport,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func probeClient(t *testing.T, endpoint, role, secret string) *s3.Client {
	t.Helper()
	return s3.New(s3.Options{
		BaseEndpoint: aws.String(endpoint),
		Region:       "us-east-1",
		UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "report-" + role, SecretAccessKey: secret}, nil
		}),
		HTTPClient:                 localClient(t, endpoint, probeDeadline),
		Retryer:                    aws.NopRetryer{},
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		Logger:                     logging.Nop{},
	})
}

func probeStatus(t *testing.T, metadata middleware.Metadata, want int) http.Header {
	t.Helper()
	response, ok := awsmiddleware.GetRawResponse(metadata).(*smithyhttp.Response)
	if !ok {
		t.Fatal("missing HTTP response metadata")
	}
	if response.StatusCode != want {
		t.Fatalf("expected HTTP %d, got %d", want, response.StatusCode)
	}
	return response.Header
}

// Check both levels. A bare 404 cannot establish that an object is absent.
// Never print SDK errors, which can include request URLs or response data.
func probeError(t *testing.T, err error, status int, code string) {
	t.Helper()
	if err == nil {
		if code != "" {
			t.Fatalf("expected HTTP %d %s, got success", status, code)
		}
		return
	}
	var response *smithyhttp.ResponseError
	var api smithy.APIError
	if !errors.As(err, &response) {
		t.Fatalf("expected HTTP %d, request failed without a response", status)
	}
	if code == "" || response.HTTPStatusCode() != status || !errors.As(err, &api) || api.ErrorCode() != code {
		t.Fatalf("expected HTTP %d %s, got an unexpected HTTP %d error", status, code, response.HTTPStatusCode())
	}
}

func TestProfile(t *testing.T) {
	roles := []string{"writer", "reader", "setup", "cleanup"}
	prefixPattern := regexp.MustCompile(`^runs/[0-9a-f]{32}/$`)
	secretPattern := regexp.MustCompile(`^[0-9a-f]{64}$`)
	seen := map[string]bool{}
	for _, project := range []string{"A", "B"} {
		endpoint := os.Getenv(project + "_ENDPOINT")
		prefix := os.Getenv(project + "_PREFIX")
		if !prefixPattern.MatchString(prefix) || seen[prefix] || seen[endpoint] {
			t.Fatal("expected different projects with unique run prefixes and ports")
		}
		seen[prefix], seen[endpoint] = true, true
		api, token := os.Getenv(project+"_HTTP"), os.Getenv(project+"_TOKEN")
		if !secretPattern.MatchString(token) || seen[token] || seen[api] {
			t.Fatal("expected a separate Playground and bearer token")
		}
		seen[api], seen[token] = true, true
		for _, role := range roles {
			secret := os.Getenv(project + "_" + strings.ToUpper(role) + "_SECRET")
			if !secretPattern.MatchString(secret) || seen[secret] {
				t.Fatal("expected distinct synthetic credentials")
			}
			seen[secret] = true
		}
	}

	for project, other := range map[string]string{"A": "B", "B": "A"} {
		t.Run(project, func(t *testing.T) {
			t.Parallel()
			endpoint := os.Getenv(project + "_ENDPOINT")
			prefix := os.Getenv(project + "_PREFIX")
			clients := map[string]*s3.Client{}
			for _, role := range roles {
				clients[role] = probeClient(t, endpoint, role, os.Getenv(project+"_"+strings.ToUpper(role)+"_SECRET"))
			}
			writer, reader := clients["writer"], clients["reader"]
			setup, cleanup := clients["setup"], clients["cleanup"]
			foreign := probeClient(t, endpoint, "reader", os.Getenv(other+"_READER_SECRET"))
			key := prefix + "reports/probe.json"
			otherKey := os.Getenv(other+"_PREFIX") + "reports/probe.json"
			const sentinel = "protected/sentinel"
			const report = `{"id":"probe","status":"COMPLETED","count":2}`
			protected := `{"project":"` + project + `"}`
			conditional := aws.String("*")

			probeGet(t, reader, probeBucket, key, "", 404, "NoSuchKey")
			probeGet(t, reader, "missing-bucket", key, "", 404, "NoSuchBucket")
			probePut(t, setup, sentinel, protected, nil, 403, "AccessDenied")
			probePut(t, setup, sentinel, protected, conditional, 200, "")
			// Neither another run's key nor its secret may arm this project.
			reportMonitor{setup, protected}.arm(t, otherKey, "deny", 403, "AccessDenied")
			foreignSetup := probeClient(t, endpoint, "setup", os.Getenv(other+"_SETUP_SECRET"))
			reportMonitor{foreignSetup, protected}.arm(t, key, "deny", 403, "AccessDenied")
			// Observe the service before the writer probe adds its own requests.
			probeReports(t, project, prefix, protected, reader, setup, cleanup)
			probePut(t, writer, key, report, nil, 403, "AccessDenied")
			probePut(t, writer, key, report, conditional, 200, "")
			probePut(t, writer, key, "replacement", conditional, 412, "PreconditionFailed")
			probeGet(t, reader, probeBucket, key, report, 200, "")

			// Vary one boundary at a time: signature, run prefix, path or operation.
			probeGet(t, foreign, probeBucket, key, "", 403, "AccessDenied")
			probeGet(t, reader, probeBucket, otherKey, "", 403, "AccessDenied")
			probePut(t, writer, otherKey, report, conditional, 403, "AccessDenied")
			probeDelete(t, cleanup, otherKey, 403, "AccessDenied")
			probePut(t, writer, prefix+"other.json", report, conditional, 403, "AccessDenied")
			probeGet(t, reader, probeBucket, sentinel, "", 403, "AccessDenied")
			probePut(t, writer, sentinel, report, conditional, 403, "AccessDenied")
			probeDelete(t, cleanup, sentinel, 403, "AccessDenied")
			probeDelete(t, setup, sentinel, 403, "AccessDenied")
			for _, client := range []*s3.Client{writer, setup, cleanup} {
				probeGet(t, client, probeBucket, key, "", 403, "AccessDenied")
			}
			for _, client := range []*s3.Client{reader, setup, cleanup} {
				probePut(t, client, key, report, conditional, 403, "AccessDenied")
			}
			for _, client := range []*s3.Client{writer, reader, setup} {
				probeDelete(t, client, key, 403, "AccessDenied")
			}
			for _, client := range clients {
				ctx, cancel := context.WithTimeout(t.Context(), probeDeadline)
				_, err := client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(probeBucket)})
				cancel()
				probeError(t, err, 403, "AccessDenied")
			}
			probeDelete(t, cleanup, key, 204, "")
			probeGet(t, reader, probeBucket, key, "", 404, "NoSuchKey")
			// Nine application attempts plus six signed writer probes,
			// including the rejected requests. Only the sentinel remains.
			reportMonitor{setup, protected}.counters(t, 15, 0)
		})
	}
}

func probePut(t *testing.T, client *s3.Client, key, body string, condition *string, status int, code string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), probeDeadline)
	defer cancel()
	out, err := client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(probeBucket), Key: aws.String(key), Body: strings.NewReader(body),
		IfNoneMatch: condition, ContentType: aws.String("application/json"),
		Metadata: map[string]string{"report-version": "1", "report-id": "probe"},
	})
	probeError(t, err, status, code)
	if err == nil {
		probeStatus(t, out.ResultMetadata, status)
	}
}

func probeGet(t *testing.T, client *s3.Client, bucket, key, want string, status int, code string, opts ...func(*s3.Options)) http.Header {
	t.Helper()
	got, headers := readObject(t, client, bucket, key, status, code, opts...)
	if code == "" && (got.body != want || got.mediaType != "application/json" ||
		!maps.Equal(got.metadata, map[string]string{"report-version": "1", "report-id": "probe"})) {
		t.Fatal("unexpected probe bytes or metadata")
	}
	return headers
}

// Read all evidence from the same response. Never treat an incomplete
// transfer as a successfully retrieved negative control.
func readObject(t *testing.T, client *s3.Client, bucket, key string, status int, code string, opts ...func(*s3.Options)) (reportObject, http.Header) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), probeDeadline)
	defer cancel()
	out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)}, opts...)
	if err != nil {
		if out != nil && out.Body != nil {
			_ = out.Body.Close()
		}
		if out != nil || ctx.Err() != nil {
			t.Fatal("indeterminate object read")
		}
		probeError(t, err, status, code)
		return reportObject{}, nil
	}
	if out == nil || out.Body == nil {
		t.Fatal("missing object response")
	}
	body, readErr := io.ReadAll(io.LimitReader(out.Body, maxBody+1))
	closeErr := out.Body.Close()
	probeError(t, nil, status, code)
	headers := probeStatus(t, out.ResultMetadata, status)
	if readErr != nil || closeErr != nil || ctx.Err() != nil || len(body) > maxBody ||
		out.ContentLength == nil || *out.ContentLength != int64(len(body)) ||
		out.ContentRange != nil || aws.ToInt32(out.MissingMeta) != 0 || len(headers.Values("Content-Type")) != 1 {
		t.Fatal("incomplete or ambiguous object response")
	}
	for name := range out.Metadata {
		if len(headers.Values("X-Amz-Meta-"+name)) != 1 {
			t.Fatal("ambiguous object metadata")
		}
	}
	return reportObject{string(body), aws.ToString(out.ContentType), out.Metadata}, headers
}

func probeDelete(t *testing.T, client *s3.Client, key string, status int, code string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), probeDeadline)
	defer cancel()
	out, err := client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(probeBucket), Key: aws.String(key)})
	probeError(t, err, status, code)
	if err == nil {
		probeStatus(t, out.ResultMetadata, status)
	}
}
