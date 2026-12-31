// The local fixture implements only the signed requests used by the report profile.
package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
)

func main() {
	check := flag.Bool("healthcheck", false, "check the local fixture")
	flag.Parse()
	if *check {
		client := http.Client{
			Timeout: 500 * time.Millisecond, Transport: &http.Transport{},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
		resp, err := client.Get("http://127.0.0.1:9000/health")
		if err != nil {
			os.Exit(1)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			os.Exit(1)
		}
		return
	}
	store := newStore(os.Getenv)
	if store == nil {
		log.Fatal("Invalid S3 fixture configuration")
	}
	server := http.Server{
		Addr: ":9000", Handler: store, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second,
		IdleTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10,
		ErrorLog: log.New(io.Discard, "", 0),
	}
	if server.ListenAndServe() != nil {
		log.Fatal("S3 fixture stopped")
	}
}

func newStore(getenv func(string) string) *store {
	prefix := getenv("PLAYGROUND_S3_PREFIX")
	if !regexp.MustCompile(`^runs/[0-9a-f]{32}/$`).MatchString(prefix) {
		return nil
	}
	valid := regexp.MustCompile(`^[0-9a-f]{64}$`)
	secrets := make(map[string]string)
	seen := make(map[string]bool)
	for _, role := range []string{"writer", "reader", "setup", "cleanup"} {
		secret := getenv("PLAYGROUND_S3_" + strings.ToUpper(role) + "_SECRET")
		if !valid.MatchString(secret) || seen[secret] {
			return nil
		}
		seen[secret] = true
		secrets["report-"+role] = secret
	}
	return &store{
		prefix: prefix, secrets: secrets, objects: make(map[string]object),
		reports: make(map[string]*reportEvidence),
	}
}

// Replay the SDK signer over the received request, including the actual body
// and every application header. Only transport-added headers may be unsigned.
func (s *store) identity(r *http.Request, body []byte) string {
	auth := r.Header.Get("Authorization")
	credential, ok := strings.CutPrefix(auth, "AWS4-HMAC-SHA256 Credential=")
	role, _, _ := strings.Cut(credential, "/")
	secret := s.secrets[role]
	if !ok || secret == "" || len(r.Header.Values("Authorization")) != 1 {
		return ""
	}
	when, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
	if err != nil || time.Since(when).Abs() > 5*time.Minute {
		return ""
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(body))
	if r.Header.Get("X-Amz-Content-Sha256") != digest {
		return ""
	}

	req := r.Clone(r.Context())
	req.Header.Del("Authorization")
	req.URL.Host, req.URL.Scheme = r.Host, "http"
	_, signed, _ := strings.Cut(auth, "SignedHeaders=")
	signed, _, _ = strings.Cut(signed, ",")
	for _, name := range []string{"connection", "accept-encoding"} {
		if !strings.Contains(";"+signed+";", ";"+name+";") {
			req.Header.Del(name)
		}
	}
	creds := aws.Credentials{AccessKeyID: role, SecretAccessKey: secret}
	err = v4.NewSigner().SignHTTP(r.Context(), creds, req, digest, "s3", "us-east-1", when,
		func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	if err != nil || subtle.ConstantTimeCompare([]byte(auth), []byte(req.Header.Get("Authorization"))) != 1 {
		return ""
	}
	return role
}
