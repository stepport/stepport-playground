package payments

import (
	"errors"
	"regexp"
)

// S3Config describes the local fixture's report-writer role. The service
// validates the profile at startup but does not yet publish reports to S3.
type S3Config struct {
	Endpoint, Region, Bucket, Prefix string
	WriterSecret                     string
}

var (
	s3RunPrefix    = regexp.MustCompile(`^runs/[0-9a-f]{32}/$`)
	s3WriterSecret = regexp.MustCompile(`^[0-9a-f]{64}$`)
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
