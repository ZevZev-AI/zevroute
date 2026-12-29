package sigv4

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// Test vectors from the AWS S3 documentation (Signature Version 4 examples).
var awsDoc = Signer{AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", Region: "us-east-1", Service: "s3"}
var docTime = time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)

func TestSigV4GetObjectHeaderExample(t *testing.T) {
	r, _ := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	r.Header.Set("Range", "bytes=0-9")
	awsDoc.Sign(r, "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", docTime)
	want := "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=host;range;x-amz-content-sha256;x-amz-date, Signature=f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if got := r.Header.Get("Authorization"); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestSigV4PresignExample(t *testing.T) {
	u, _ := url.Parse("https://examplebucket.s3.amazonaws.com/test.txt")
	got := awsDoc.Presign(http.MethodGet, u, 86400*time.Second, docTime)
	if !strings.HasSuffix(got, "X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404") {
		t.Fatalf("presigned = %s", got)
	}
}

// The AWS SigV4 test suite's get-vanilla and a path that needs strict
// encoding (non-S3 services encode segments twice).
func TestSigV4ServiceRequests(t *testing.T) {
	s := Signer{AccessKey: "AKIDEXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", Region: "us-east-1", Service: "service"}
	at := time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)
	r, _ := http.NewRequest(http.MethodGet, "https://example.amazonaws.com/", nil)
	s.Sign(r, EmptyPayload, at)
	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"
	if got := r.Header.Get("Authorization"); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if r.Header.Get("x-amz-content-sha256") != "" {
		t.Fatal("x-amz-content-sha256 is for S3 only")
	}

	s.SessionToken = "tok"
	r, _ = http.NewRequest(http.MethodPost, "https://bedrock-runtime.us-east-1.amazonaws.com/model/anthropic.m-v1:0/invoke", nil)
	s.Sign(r, EmptyPayload, at)
	if r.URL.EscapedPath() != "/model/anthropic.m-v1%3A0/invoke" || r.URL.String() != "https://bedrock-runtime.us-east-1.amazonaws.com/model/anthropic.m-v1%3A0/invoke" {
		t.Fatalf("wire path = %s", r.URL.String())
	}
	if !strings.Contains(r.Header.Get("Authorization"), "SignedHeaders=host;x-amz-date;x-amz-security-token,") || r.Header.Get("x-amz-security-token") != "tok" {
		t.Fatalf("session token: %v", r.Header)
	}
}
