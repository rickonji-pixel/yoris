package archive

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"testing"

	cos "github.com/tencentyun/cos-go-sdk-v5"
)

type statusTransport int

func (s statusTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: int(s), Header: make(http.Header), Request: req,
		Body: io.NopCloser(strings.NewReader("<Error><Code>test</Code></Error>")),
	}, nil
}

func TestCOSGetDistinguishesMissingFromForbidden(t *testing.T) {
	addr, _ := url.Parse("https://objects.example")
	for _, status := range []int{http.StatusNotFound, http.StatusForbidden} {
		c := &COS{client: cos.NewClient(&cos.BaseURL{BucketURL: addr}, &http.Client{Transport: statusTransport(status)})}
		_, err := c.Get(context.Background(), "archive/contents/aa/object")
		if err == nil || errors.Is(err, fs.ErrNotExist) != (status == http.StatusNotFound) {
			t.Fatalf("HTTP %d: %v", status, err)
		}
	}
}
