package downloader

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/ipanalytics/rir-sql-forge/internal/sources"
)

// Client downloads source files using an HTTP client.
type Client struct {
	HTTPClient *http.Client
}

// Download streams src.URL into tempDir and returns a source with LocalPath set.
// Transient network failures (TLS handshake timeouts, EOF mid-transfer, 5xx, 429)
// are retried with backoff: RIR mirrors drop connections routinely, and one bad
// handshake used to fail the whole nightly database build.
func (c Client) Download(ctx context.Context, tempDir string, src sources.Source) (sources.Source, error) {
	if src.URL == "" {
		return src, nil
	}
	delays := []time.Duration{5 * time.Second, 15 * time.Second}
	var lastErr error
	for attempt := 0; attempt <= len(delays); attempt++ {
		out, err := c.downloadOnce(ctx, tempDir, src)
		if err == nil {
			return out, nil
		}
		lastErr = err
		if !retryable(err) || attempt == len(delays) {
			return src, err
		}
		fmt.Fprintf(os.Stderr, "download %s: попытка %d из %d не удалась (%v), повтор через %s\n",
			src.URL, attempt+1, len(delays)+1, err, delays[attempt])
		select {
		case <-ctx.Done():
			return src, ctx.Err()
		case <-time.After(delays[attempt]):
		}
	}
	return src, lastErr
}

// retryable keeps permanent failures permanent: a 4xx other than 429 is a wrong
// URL or a removed file, and repeating it only wastes the build window.
func retryable(err error) bool {
	var status *statusError
	if errors.As(err, &status) {
		return status.code == http.StatusTooManyRequests || status.code >= 500
	}
	return true
}

type statusError struct {
	url  string
	code int
}

func (e *statusError) Error() string {
	return fmt.Sprintf("download %s: HTTP %d", e.url, e.code)
}

func (c Client) downloadOnce(ctx context.Context, tempDir string, src sources.Source) (sources.Source, error) {
	if err := os.MkdirAll(tempDir, 0o755); err != nil {
		return src, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src.URL, nil)
	if err != nil {
		return src, err
	}
	httpClient := c.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Minute}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return src, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return src, &statusError{url: src.URL, code: resp.StatusCode}
	}
	name := filepath.Base(req.URL.Path)
	if name == "." || name == "/" || name == "" {
		name = src.RIR + ".db"
	}
	path := filepath.Join(tempDir, name)
	tmp := path + ".part"
	file, err := os.Create(tmp)
	if err != nil {
		return src, err
	}
	_, copyErr := io.Copy(file, resp.Body)
	closeErr := file.Close()
	if copyErr != nil {
		_ = os.Remove(tmp)
		return src, copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return src, closeErr
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return src, err
	}
	src.LocalPath = path
	return src, nil
}
