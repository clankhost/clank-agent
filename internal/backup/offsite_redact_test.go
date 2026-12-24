package backup

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	clankv1 "github.com/clankhost/clank-agent/gen/clank/v1"
)

const presignedQuery = "X-Amz-Credential=AKIAEXAMPLE%2F20261223&X-Amz-Signature=deadbeefcafef00d"

// A transport failure must not put the presigned URL's signature into the
// error, which is logged and sent to the control plane as the restore error.
func TestDownloadOffsiteTransportErrorRedactsPresignedURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	signedURL := srv.URL + "/bucket/backup.tar.gz?" + presignedQuery
	srv.Close() // connection refused from here on

	exec := newExecutor(&fakeDockerManager{imagePresent: true}, newHelperImageCoordinator(), time.Second)
	exec.httpClient = &http.Client{Timeout: 2 * time.Second}
	exec.urlValidator = allowLoopbackValidator

	err := exec.downloadOffsite(context.Background(), &clankv1.BackupCommand{ProjectSlug: "proj", ServiceSlug: "db", BackupId: "bkp"}, "bkp", signedURL)
	if err == nil {
		t.Fatal("downloadOffsite succeeded against a closed server")
	}
	msg := err.Error()
	for _, secret := range []string{"X-Amz-Signature", "deadbeefcafef00d", "AKIAEXAMPLE", presignedQuery} {
		if strings.Contains(msg, secret) {
			t.Fatalf("error leaks %q: %s", secret, msg)
		}
	}
	if !strings.Contains(msg, "/bucket/backup.tar.gz") {
		t.Fatalf("error lost the redacted location: %s", msg)
	}
}

func TestScrubURLError(t *testing.T) {
	raw := "https://user:pw@s3.example.com/b/k?" + presignedQuery
	wrapped := &url.Error{Op: "Get", URL: raw, Err: errors.New("dial tcp: connection refused")}
	if got := scrubURLError(wrapped, raw).Error(); got != "dial tcp: connection refused" {
		t.Fatalf("scrubURLError(*url.Error) = %q", got)
	}

	// Errors that embed the URL some other way are rewritten too.
	embedded := errors.New("bad request to " + raw)
	got := scrubURLError(embedded, raw).Error()
	if strings.Contains(got, "X-Amz-Signature") || strings.Contains(got, "pw@") {
		t.Fatalf("scrubURLError left secrets in %q", got)
	}

	if scrubURLError(nil, raw) != nil {
		t.Fatal("scrubURLError(nil) != nil")
	}
}

func TestValidateOffsiteURLParseErrorRedacted(t *testing.T) {
	raw := "https://s3.example.com/%zz?" + presignedQuery
	err := validateHTTPSOffsiteURL(raw)
	if err == nil {
		t.Fatal("expected parse error")
	}
	if strings.Contains(err.Error(), "deadbeefcafef00d") {
		t.Fatalf("validation error leaks signature: %v", err)
	}
}
