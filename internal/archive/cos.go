// Package archive stores one frozen task snapshot per object, outside the execution hot path.
package archive

import (
	"bytes"
	"context"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/serviceconfig"
	"e.coding.net/xverse-git/rickon-self/yoris/internal/taskstate"
	"fmt"
	cos "github.com/tencentyun/cos-go-sdk-v5"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Store interface {
	Put(context.Context, string, []byte) error
	Get(context.Context, string) ([]byte, error)
}
type COS struct{ client *cos.Client }

func New(c serviceconfig.COS) (*COS, error) {
	if c.Bucket == "" {
		return nil, nil
	}
	if c.Region == "" || c.SecretID == "" || c.SecretKey == "" || c.Prefix == "" {
		return nil, fmt.Errorf("incomplete COS configuration")
	}
	u, e := url.Parse("https://" + c.Bucket + ".cos." + c.Region + ".myqcloud.com")
	if e != nil {
		return nil, e
	}
	client := cos.NewClient(&cos.BaseURL{BucketURL: u}, &http.Client{Timeout: 60 * time.Second, Transport: &cos.AuthorizationTransport{SecretID: c.SecretID, SecretKey: c.SecretKey}, CheckRedirect: func(*http.Request, []*http.Request) error { return fmt.Errorf("archive redirects disabled") }})
	return &COS{client}, nil
}
func (c *COS) Put(ctx context.Context, key string, b []byte) error {
	_, e := c.client.Object.Put(ctx, key, bytes.NewReader(b), nil)
	if e != nil {
		return fmt.Errorf("COS upload failed: %w", e)
	}
	return nil
}

// Delete is intentionally optional on Store. Session archive GC only calls it
// for a superseded snapshot key whose session and generation have been checked.
func (c *COS) Delete(ctx context.Context, key string) error {
	if _, err := c.client.Object.Delete(ctx, key); err != nil {
		return fmt.Errorf("COS snapshot cleanup failed: %w", err)
	}
	return nil
}
func (c *COS) Get(ctx context.Context, key string) ([]byte, error) {
	r, e := c.client.Object.Get(ctx, key, nil)
	if e != nil {
		if cos.IsNotFoundError(e) {
			return nil, fmt.Errorf("COS object missing: %w", fs.ErrNotExist)
		}
		if r != nil && r.Response != nil && (r.StatusCode == http.StatusForbidden || r.StatusCode == http.StatusUnauthorized) {
			return nil, fmt.Errorf("COS object read denied: %w", fs.ErrPermission)
		}
		return nil, fmt.Errorf("COS download failed: %w", e)
	}
	defer r.Body.Close()
	b, e := io.ReadAll(io.LimitReader(r.Body, taskstate.MaxBytes+1))
	if len(b) > taskstate.MaxBytes {
		return nil, fmt.Errorf("archive too large")
	}
	return b, e
}
func Key(prefix, home, task string) string {
	return strings.Trim(prefix, "/") + "/" + taskstate.Hash([]byte(home))[:16] + "/tasks/" + task + "/state.json"
}
