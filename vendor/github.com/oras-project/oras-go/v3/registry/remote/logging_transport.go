/*
Copyright The ORAS Authors.
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package remote

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
)

// sensitiveHeaders is the set of headers whose values are scrubbed from logs.
var sensitiveHeaders = []string{
	"Authorization",
	"Cookie",
	"Proxy-Authorization",
	"Set-Cookie",
}

// urlHeaders is the set of headers whose values are URLs and must have their
// query strings, fragments, and userinfo passwords stripped from logs.
var urlHeaders = []string{
	"Content-Location",
	"Location",
	"Referer",
}

// loggingPayloadSizeLimit is the maximum number of response body bytes printed.
const loggingPayloadSizeLimit int64 = 16 * 1024 // 16 KiB

// requestCounter assigns a unique sequential ID to each logged
// request/response pair. Because oras-go performs concurrent HTTP requests
// (e.g. parallel blob fetches), the ID lets callers correlate a request log
// line with its corresponding response log line when output is interleaved.
var requestCounter atomic.Uint64

// LoggingTransport is an http.RoundTripper that logs every request and its
// response at slog.LevelDebug. It is safe for concurrent use.
//
// Usage:
//
//	reg := remote.NewRegistry("example.com")
//	reg.Client = &auth.Client{
//	    Client: &http.Client{
//	        Transport: remote.NewLoggingTransport(http.DefaultTransport, nil),
//	    },
//	}
type LoggingTransport struct {
	// SensitiveHeaders lists additional header names whose values are scrubbed
	// from the log, in addition to Authorization, Cookie, Proxy-Authorization
	// and Set-Cookie. Names are matched case-insensitively. It must not be
	// modified after the transport is first used.
	SensitiveHeaders []string

	inner  http.RoundTripper
	logger *slog.Logger
}

// NewLoggingTransport wraps inner with request/response debug logging.
// If logger is nil, slog.Default() is used. If inner is nil,
// http.DefaultTransport is used.
func NewLoggingTransport(inner http.RoundTripper, logger *slog.Logger) *LoggingTransport {
	if inner == nil {
		inner = http.DefaultTransport
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &LoggingTransport{inner: inner, logger: logger}
}

// RoundTrip implements http.RoundTripper, logging the request and response.
func (t *LoggingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !t.logger.Enabled(req.Context(), slog.LevelDebug) {
		return t.inner.RoundTrip(req)
	}

	id := requestCounter.Add(1) - 1

	t.logger.Debug(req.Method,
		"id", id,
		"url", redactURL(req.URL),
		"header", formatHeaders(req.Header, t.SensitiveHeaders),
	)

	resp, err := t.inner.RoundTrip(req)
	if err != nil {
		t.logger.Debug("Response",
			"id", id,
			"error", err,
		)
		return resp, err
	}

	t.logger.Debug("Response",
		"id", id,
		"status", resp.Status,
		"header", formatHeaders(resp.Header, t.SensitiveHeaders),
		"body", formatResponseBody(resp),
	)
	return resp, nil
}

// redactURL returns u as a string with any query string, fragment, and
// userinfo password removed.
func redactURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	redacted := *u
	redacted.RawQuery = ""
	redacted.ForceQuery = false
	redacted.Fragment = ""
	redacted.RawFragment = ""
	return redacted.Redacted()
}

// redactURLString parses raw as a URL and returns its redacted form, or
// "*****" if raw cannot be parsed as a URL.
func redactURLString(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "*****"
	}
	return redactURL(u)
}

// formatHeaders returns a human-readable representation of the headers with
// the values of sensitiveHeaders and of extra replaced by "*****", and URL
// values in urlHeaders redacted via redactURLString.
func formatHeaders(header http.Header, extra []string) string {
	if len(header) == 0 {
		return "   Empty header"
	}
	var parts []string
	for k, v := range header {
		var val string
		switch {
		case isSensitiveHeader(k, extra):
			val = "*****"
		case isURLHeader(k):
			redacted := make([]string, len(v))
			for i, raw := range v {
				redacted[i] = redactURLString(raw)
			}
			val = strings.Join(redacted, ", ")
		default:
			val = strings.Join(v, ", ")
		}
		parts = append(parts, fmt.Sprintf("   %q: %q", k, val))
	}
	return strings.Join(parts, "\n")
}

// isSensitiveHeader reports whether the value of the named header must be
// scrubbed, either because it is in sensitiveHeaders or in extra.
func isSensitiveHeader(name string, extra []string) bool {
	matches := func(h string) bool { return strings.EqualFold(name, h) }
	return slices.ContainsFunc(sensitiveHeaders, matches) || slices.ContainsFunc(extra, matches)
}

// isURLHeader reports whether the named header carries a URL whose query
// string, fragment, and userinfo password should be redacted.
func isURLHeader(name string) bool {
	return slices.ContainsFunc(urlHeaders, func(h string) bool {
		return strings.EqualFold(name, h)
	})
}

// formatResponseBody reads up to loggingPayloadSizeLimit bytes from the
// response body and returns them as a string, then restores resp.Body so
// subsequent reads by the caller see the full body. Redirect (3xx) responses,
// non-printable content types, and bodies containing potential credentials are
// not printed.
func formatResponseBody(resp *http.Response) string {
	if resp.Body == nil || resp.Body == http.NoBody {
		return "   No response body"
	}
	if resp.StatusCode >= http.StatusMultipleChoices && resp.StatusCode < http.StatusBadRequest {
		return "   Response body not printed for redirect"
	}

	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		return "   Response body without content type not printed"
	}
	if !isLoggableContentType(contentType) {
		return fmt.Sprintf("   Response body of content type %q not printed", contentType)
	}

	// Read up to the limit into buf, then restore resp.Body by prepending
	// the already-read bytes ahead of the remaining body.
	var buf bytes.Buffer
	if _, err := io.CopyN(&buf, resp.Body, loggingPayloadSizeLimit+1); err != nil && err != io.EOF {
		return fmt.Sprintf("   Error reading response body: %v", err)
	}

	// Restore: callers see buf contents followed by any unread remainder.
	remaining := resp.Body
	resp.Body = struct {
		io.Reader
		io.Closer
	}{
		Reader: io.MultiReader(bytes.NewReader(buf.Bytes()), remaining),
		Closer: remaining,
	}

	body := buf.String()
	if len(body) == 0 {
		return "   Response body is empty"
	}
	if containsCredentialFields(body) {
		return "   Response body redacted (potential credentials)"
	}
	if int64(len(body)) > loggingPayloadSizeLimit {
		return body[:loggingPayloadSizeLimit] + "\n...(truncated)"
	}
	return body
}

// isLoggableContentType returns true for JSON and plain-text content types.
func isLoggableContentType(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return false
	}
	switch mediaType {
	case "application/json", "text/plain", "text/html":
		return true
	}
	return strings.HasSuffix(mediaType, "+json")
}

// credentialFieldKeys are JSON object keys that may hold secrets. Matching is
// done on the quoted key, which is enough to exclude near-misses such as
// "token_type".
var credentialFieldKeys = []string{
	`"token"`,
	`"access_token"`,
	`"refresh_token"`,
	`"id_token"`,
	`"client_secret"`,
	`"password"`,
	`"secret"`,
}

// containsCredentialFields returns true if the body appears to contain
// authentication tokens that should not be logged.
func containsCredentialFields(body string) bool {
	lower := strings.ToLower(body)
	for _, key := range credentialFieldKeys {
		if strings.Contains(lower, key) {
			return true
		}
	}
	return false
}
