package payments

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"regexp"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/logging"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// S3Config describes the local fixture's conditional report-writer role.
type S3Config struct {
	Endpoint, Region, Bucket, Prefix string
	WriterSecret                     string
}

var (
	s3RunPrefix    = regexp.MustCompile(`^runs/[0-9a-f]{32}/$`)
	s3WriterSecret = regexp.MustCompile(`^[0-9a-f]{64}$`)
	s3ReportID     = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

func (cfg S3Config) validate(token string) error {
	switch {
	case cfg.Endpoint != "http://s3:9000":
		return errors.New("PLAYGROUND_S3_ENDPOINT must use the local fixture")
	case cfg.Region != "us-east-1":
		return errors.New("PLAYGROUND_S3_REGION must use the fixture region")
	case cfg.Bucket != "playground-reports":
		return errors.New("PLAYGROUND_S3_BUCKET must use the fixture bucket")
	case !s3RunPrefix.MatchString(cfg.Prefix):
		return errors.New("PLAYGROUND_S3_PREFIX must use the fixture's run prefix with a 32-character lowercase hex ID")
	case !s3WriterSecret.MatchString(cfg.WriterSecret) || cfg.WriterSecret == token:
		return errors.New("PLAYGROUND_S3_WRITER_SECRET must be 64 lowercase hex characters and differ from PLAYGROUND_TOKEN")
	}
	return nil
}

// Use a fresh connection per write. Never follow a proxy or allow the SDK
// to send the fixture's credentials to a different destination.
func s3Transport() *http.Transport {
	dialer := net.Dialer{Timeout: defaultTimeout}
	return &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != "s3:9000" {
				return nil, errors.New("unexpected S3 destination")
			}
			return dialer.DialContext(ctx, network, address)
		},
	}
}

func (cfg S3Config) writer(transport http.RoundTripper) func(context.Context, report) error {
	client := s3.New(s3.Options{
		BaseEndpoint: aws.String(cfg.Endpoint),
		Region:       cfg.Region,
		UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "report-writer", SecretAccessKey: cfg.WriterSecret}, nil
		}),
		HTTPClient: &http.Client{
			Transport:     transport,
			Timeout:       defaultTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		Retryer:                    aws.NopRetryer{},
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		Logger:                     logging.Nop{},
	})
	return func(ctx context.Context, result report) error {
		key := cfg.Prefix + "reports/" + result.ID + ".json"
		if len(key) > 1024 || !s3ReportID.MatchString(result.ID) || result.Status != "COMPLETED" ||
			result.Count == nil || *result.Count < 0 {
			return errors.New("invalid S3 report snapshot")
		}
		body, err := json.Marshal(result)
		if err != nil {
			return errors.New("cannot encode S3 report")
		}
		out, err := client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: aws.String(cfg.Bucket), Key: aws.String(key), Body: bytes.NewReader(body),
			ContentType: aws.String("application/json"), IfNoneMatch: aws.String("*"),
			Metadata: map[string]string{"report-version": "1", "report-id": result.ID},
		})
		// A timeout can mean the write committed but its reply was lost.
		// Do not replay it or expose the key, signed request or SDK error.
		if err == nil && ctx.Err() == nil {
			response, ok := awsmiddleware.GetRawResponse(out.ResultMetadata).(*smithyhttp.Response)
			if ok && response.StatusCode == http.StatusOK {
				return nil
			}
		}
		return errors.New("S3 report write unconfirmed")
	}
}
