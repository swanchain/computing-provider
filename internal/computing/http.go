package computing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"strings"
	"time"
)

// ModelServerError represents a non-2xx HTTP response from the model server.
// It preserves the original status code and body so callers can propagate
// meaningful error codes (e.g. 400, 404, 429, 503) to Swan Inference.
type ModelServerError struct {
	StatusCode int    // HTTP status code from the model server
	Body       []byte // Raw response body
	Message    string // Parsed error message (from OpenAI error format or raw body)
}

func (e *ModelServerError) Error() string {
	return fmt.Sprintf("model server returned HTTP %d: %s", e.StatusCode, e.Message)
}

// parseModelServerError attempts to extract a human-readable error message
// from the model server response body, trying OpenAI error format first.
func parseModelServerError(statusCode int, body []byte) *ModelServerError {
	mse := &ModelServerError{
		StatusCode: statusCode,
		Body:       body,
	}

	// Try OpenAI-compatible error format: {"error":{"message":"...","type":"..."}}
	var openAIErr struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &openAIErr); err == nil && openAIErr.Error.Message != "" {
		mse.Message = openAIErr.Error.Message
		return mse
	}

	// SGLang and vLLM: {"object":"error","message":"...","type":"...","code":400}
	var flatErr struct {
		Object  string `json:"object"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &flatErr); err == nil && flatErr.Object == "error" && flatErr.Message != "" {
		mse.Message = flatErr.Message
		return mse
	}

	// Fall back to raw body (truncated)
	msg := string(body)
	if len(msg) > 200 {
		msg = msg[:200] + "..."
	}
	if msg == "" {
		msg = http.StatusText(statusCode)
	}
	mse.Message = msg
	return mse
}

type HttpClient struct {
	host   string
	header http.Header
}

func NewHttpClient(host string, header http.Header) *HttpClient {
	return &HttpClient{
		host:   host,
		header: header,
	}
}

func (c *HttpClient) PostJSON(api string, data any, dest any) error {
	return c.PostJSONContext(context.Background(), api, data, dest)
}

// PostJSONContext is PostJSON bound to ctx: cancelling it aborts the request,
// which a model server reads as the client going away and stops generating.
func (c *HttpClient) PostJSONContext(ctx context.Context, api string, data any, dest any) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return c.RequestContext(ctx, http.MethodPost, api, bytes.NewReader(b), dest, "application/json")
}

func (c *HttpClient) Request(method string, api string, body io.Reader, dest any, contentType ...string) (err error) {
	return c.RequestContext(context.Background(), method, api, body, dest, contentType...)
}

// RequestContext is Request bound to ctx.
func (c *HttpClient) RequestContext(ctx context.Context, method string, api string, body io.Reader, dest any, contentType ...string) (err error) {
	if body != nil {
		rb, _ := io.ReadAll(body)
		body = bytes.NewReader(rb)
	}

	if reflect.ValueOf(dest).Kind() != reflect.Ptr {
		return errors.New("dest is not a pointer")
	}

	url := c.host
	if strings.HasPrefix(api, "/") {
		url += api
	} else {
		url += "/" + api
	}

	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return
	}
	for key := range c.header {
		req.Header.Set(key, c.header.Get(key))
	}
	if len(contentType) > 0 {
		req.Header.Set("Content-Type", contentType[0])
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return
	}
	bd, err := io.ReadAll(resp.Body)
	if err != nil {
		return
	}

	// Check for non-2xx status codes from the model server
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseModelServerError(resp.StatusCode, bd)
	}

	if err = json.Unmarshal(bd, dest); err != nil {
		return
	}

	if check, ok := dest.(ResultChecker); ok {
		return check.Check()
	}
	return
}

func defaultTransportDialContext(dialer *net.Dialer) func(context.Context, string, string) (net.Conn, error) {
	return dialer.DialContext
}

var httpClient = &http.Client{
	Transport: &http.Transport{
		DialTLSContext: dialBackendTLS,
		DialContext: defaultTransportDialContext(&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	},
}

type ResultChecker interface {
	Check() error
}
