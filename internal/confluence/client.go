// Package confluence provides a minimal client for the Confluence Cloud REST API v2,
// covering the subset of endpoints needed by the confluence-mcp server.
package confluence

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"time"
)

// Client is a Confluence Cloud REST API v2 client authenticated via Basic auth
// using an account email and API token.
type Client struct {
	httpClient *http.Client
	baseURL    *url.URL
	email      string
	token      string
}

const (
	// maxResponseBytes caps JSON response bodies so that an unexpected or
	// hostile response cannot exhaust memory.
	maxResponseBytes = 4 << 20

	// maxAttachmentBytes caps attachment downloads. Attachment content is
	// base64-encoded into a tool result, so oversized files are rejected
	// rather than returned to the MCP client.
	maxAttachmentBytes = 8 << 20
)

// readLimited reads at most limit bytes from r and reports an error if the
// payload is larger than the limit.
func readLimited(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("confluence: response body exceeds the %d byte limit", limit)
	}
	return data, nil
}

// NewClient creates a Client for the given Confluence Cloud base URL (e.g.
// "https://your-domain.atlassian.net"). If httpClient is nil,
// a client with a 30-second timeout is used.
func NewClient(baseURL, email, token string, httpClient *http.Client) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("confluence: invalid base URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("confluence: base URL must be an absolute http(s) URL")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, fmt.Errorf("confluence: base URL must not contain credentials, a query, or a fragment")
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 30 * time.Second}
	}
	// Accept site URLs copied with a trailing /wiki, including API gateway
	// prefixes, without constructing /wiki/wiki/... request paths.
	u.RawPath = strings.TrimSuffix(strings.TrimRight(u.EscapedPath(), "/"), "/wiki")
	u.Path, err = url.PathUnescape(u.RawPath)
	if err != nil {
		return nil, fmt.Errorf("confluence: invalid base URL path: %w", err)
	}
	return &Client{
		httpClient: httpClient,
		baseURL:    u,
		email:      email,
		token:      token,
	}, nil
}

// APIError represents a non-2xx response from the Confluence REST API.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("confluence: request failed with status %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("confluence: request failed with status %d", e.StatusCode)
}

// doJSON sends a request with an optional JSON-encoded body and decodes a
// JSON response into out (if non-nil). path is resolved relative to the
// client's base URL.
func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, body any, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("confluence: encoding request body: %w", err)
		}
		reader = bytes.NewReader(b)
	}

	req, err := c.newRequest(ctx, method, path, query, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("confluence: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := readLimited(resp.Body, maxResponseBytes)
	if err != nil {
		return fmt.Errorf("confluence: reading response body: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, respBody)
	}

	return decodeResponse(respBody, out)
}

func decodeResponse(body []byte, out any) error {
	if out == nil {
		return nil
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return fmt.Errorf("confluence: expected a JSON response but received an empty body or null; verify the resource before retrying a write")
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("confluence: decoding response body: %w", err)
	}
	return nil
}

func (c *Client) CurrentAccountID(ctx context.Context) (string, error) {
	var user User
	if err := c.doJSON(ctx, "GET", "wiki/rest/api/user/current", nil, nil, &user); err != nil {
		return "", err
	}
	if user.AccountID == "" {
		return "", fmt.Errorf("current Confluence user has no account ID")
	}
	return user.AccountID, nil
}

// PageAddress returns the stable browser permalink for a page ID.
func (c *Client) PageAddress(id string) string {
	u := c.baseURL.JoinPath("wiki", "pages", "viewpage.action")
	u.RawQuery = url.Values{"pageId": {id}}.Encode()
	return u.String()
}

// newRequest builds an HTTP request with Basic auth.
func (c *Client) newRequest(ctx context.Context, method, path string, query url.Values, body io.Reader) (*http.Request, error) {
	u := *c.baseURL
	u.RawPath = strings.TrimSuffix(u.EscapedPath(), "/") + "/" + strings.TrimPrefix(path, "/")
	var err error
	u.Path, err = url.PathUnescape(u.RawPath)
	if err != nil {
		return nil, fmt.Errorf("confluence: invalid request path: %w", err)
	}
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	if query != nil {
		u.RawQuery = query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, fmt.Errorf("confluence: creating request: %w", err)
	}

	req.SetBasicAuth(c.email, c.token)
	return req, nil
}

// parseAPIError attempts to extract an error message from an API response body.
func parseAPIError(statusCode int, body []byte) error {
	var errResp struct {
		Message string `json:"message"`
		Errors  []struct {
			Title  string `json:"title"`
			Detail string `json:"detail"`
		} `json:"errors"`
	}

	if len(body) > 0 {
		if err := json.Unmarshal(body, &errResp); err == nil {
			if errResp.Message != "" {
				return &APIError{StatusCode: statusCode, Message: errResp.Message}
			}
			if len(errResp.Errors) > 0 {
				var messages []string
				for _, item := range errResp.Errors {
					message := item.Title
					if item.Detail != "" {
						if message != "" {
							message += ": "
						}
						message += item.Detail
					}
					if message != "" {
						messages = append(messages, message)
					}
				}
				return &APIError{StatusCode: statusCode, Message: strings.Join(messages, "; ")}
			}
		}
	}

	return &APIError{StatusCode: statusCode}
}

// doMultipart sends a multipart/form-data request with file data.
func (c *Client) doMultipart(ctx context.Context, method, path string, query url.Values, filename, mimeType string, data []byte, out any) error {
	if strings.TrimSpace(filename) == "" || strings.ContainsAny(filename, "\r\n\x00") {
		return fmt.Errorf("confluence: attachment filename must be non-blank and contain no CR, LF, or NUL characters")
	}
	if mimeType != "" {
		if _, _, err := mime.ParseMediaType(mimeType); err != nil || strings.ContainsAny(mimeType, "\r\n\x00") {
			return fmt.Errorf("confluence: invalid attachment MIME type %q", mimeType)
		}
	}
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", multipart.FileContentDisposition("file", filename))
	if mimeType != "" {
		h.Set("Content-Type", mimeType)
	}
	part, err := writer.CreatePart(h)
	if err != nil {
		return fmt.Errorf("confluence: creating multipart part: %w", err)
	}
	if _, err := part.Write(data); err != nil {
		return fmt.Errorf("confluence: writing multipart data: %w", err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("confluence: closing multipart writer: %w", err)
	}

	req, err := c.newRequest(ctx, method, path, query, &buf)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Atlassian-Token", "no-check")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("confluence: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := readLimited(resp.Body, maxResponseBytes)
	if err != nil {
		return fmt.Errorf("confluence: reading response body: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, respBody)
	}

	return decodeResponse(respBody, out)
}
