//go:build s3profile

package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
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
			probeGet(t, setup, probeBucket, sentinel, protected, 200, "")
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

func probeGet(t *testing.T, client *s3.Client, bucket, key, want string, status int, code string) http.Header {
	t.Helper()
	return checkObject(t, client, bucket, key, want, "probe", status, code)
}

func checkObject(t *testing.T, client *s3.Client, bucket, key, want, id string, status int, code string) http.Header {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), probeDeadline)
	defer cancel()
	out, err := client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
	if err == nil {
		defer out.Body.Close()
	}
	probeError(t, err, status, code)
	if err != nil {
		return nil
	}
	headers := probeStatus(t, out.ResultMetadata, status)
	body, err := io.ReadAll(io.LimitReader(out.Body, (64<<10)+1))
	if err != nil || sha256.Sum256(body) != sha256.Sum256([]byte(want)) || string(body) != want ||
		out.ContentLength == nil || *out.ContentLength != int64(len(want)) ||
		aws.ToString(out.ContentType) != "application/json" || len(out.Metadata) != 2 ||
		out.Metadata["report-version"] != "1" || out.Metadata["report-id"] != id {
		t.Fatal("unexpected object bytes or metadata")
	}
	return headers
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
