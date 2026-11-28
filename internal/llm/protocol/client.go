// Package protocol implements the streaming model protocols used by direct
// endpoints and compatible gateways. A Client binds credentials to an endpoint.
package protocol

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"ori/internal/llm"
)

// Supported wire protocols. Each name identifies the format, not a vendor.
const (
	Chat      string = "chat"
	Responses string = "responses"
	Anthropic string = "anthropic"
)

// Client is a reusable connection to a versioned API base URL.
type Client struct {
	api, base, key string
	responses      ResponsesOptions
	idleTimeout    time.Duration
}

// New creates a connection. base includes the API version (usually /v1).
func New(api, base, key string) (*Client, error) {
	if !Supported(api) {
		return nil, fmt.Errorf("unsupported model protocol %q", api)
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("api_base must be an absolute HTTP(S) API base URL without credentials, query or fragment")
	}
	base = strings.TrimRight(base, "/")
	return &Client{api: api, base: base, key: key, idleTimeout: time.Minute}, nil
}

// ResponsesOptions configures server-side storage and hosted search for one connection.
type ResponsesOptions struct {
	Store          bool
	WebSearch      bool
	VectorStoreIDs []string
}

// WithResponses returns a client with connection-scoped Responses settings.
func (c *Client) WithResponses(opts ResponsesOptions) *Client {
	next := *c
	opts.VectorStoreIDs = slices.Clone(opts.VectorStoreIDs)
	next.responses = opts
	return &next
}

// Supported reports whether api has a native streaming adapter.
func Supported(api string) bool { return api == Chat || api == Responses || api == Anthropic }

// API returns the default wire protocol for the connection.
func (c *Client) API() string { return c.api }

// Stream starts a generation and publishes immutable partial messages.
func (c *Client) Stream(ctx context.Context, model llm.Model, history llm.Context, opts llm.StreamOptions) llm.EventStream {
	out := make(chan llm.StreamEvent, 8)
	model.API = cmp.Or(model.API, c.api)
	model.ID = cmp.Or(opts.ModelOverride, model.ID)
	go func() {
		defer close(out)
		s := newStream(ctx, out, model)
		s.emit(llm.StreamEvent{Kind: llm.StreamEventStart})
		err := c.generate(ctx, model, history, opts, s)
		s.finish(err)
	}()
	return out
}

type object = map[string]any

func canReplayThinking(message llm.AssistantMessage, model llm.Model, origin json.RawMessage) bool {
	return sameModel(message, model) && len(message.ProviderState) != 0 && bytes.Equal(message.ProviderState, origin)
}

func (c *Client) generate(ctx context.Context, model llm.Model, history llm.Context, opts llm.StreamOptions, s *stream) error {
	headers := c.requestHeaders(model, opts)
	s.hasCredentials = headers.Get("Authorization") != "" || headers.Get("x-api-key") != "" || len(opts.ExtraHeaders) > 0 || len(model.Headers) > 0
	origin := replayOrigin(c.base, headers)
	if model.API != Responses {
		s.thinkingOrigin = json.RawMessage(strconv.Quote(origin))
	}
	var path string
	var body object
	var consume func([]byte) (bool, error)
	var err error
	switch model.API {
	case Chat:
		path = "/chat/completions"
		body, err = chatRequest(model, history, opts, s.thinkingOrigin)
		consume = s.chatEvent
	case Responses:
		path = "/responses"
		hosted := c.responses
		if opts.APIKey != "" || len(opts.ExtraHeaders) > 0 || len(model.Headers) > 0 {
			configured := c.requestHeaders(llm.Model{API: model.API}, llm.StreamOptions{})
			if origin != replayOrigin(c.base, configured) {
				hosted = ResponsesOptions{}
			}
		}
		body, err = hosted.request(model, history, opts, s, origin)
		consume = s.responsesEvent
	case Anthropic:
		path = "/messages"
		body, err = anthropicRequest(model, history, opts, s.thinkingOrigin)
		consume = s.anthropicEvent
	default:
		return fmt.Errorf("unsupported model protocol %q", model.API)
	}
	if err != nil {
		return err
	}
	for k, v := range opts.ExtraBodyProps {
		if model.API == Responses && (k == "store" || k == "previous_response_id" || k == "input" || k == "conversation") {
			return fmt.Errorf("Responses history field %q is managed by the connection", k)
		}
		body[k] = v
	}
	body["stream"] = true
	body["model"] = model.ID
	err = c.streamRequest(ctx, model.API, headers, path, body, consume)
	var status *httpModelError
	if s.responses != nil && s.responses.fullInput != nil && errors.As(err, &status) && status.missingPreviousResponse() {
		// The server rejected the parent ID before any stream or tool ran.
		delete(body, "previous_response_id")
		body["input"] = s.responses.fullInput
		return c.streamRequest(ctx, model.API, headers, path, body, consume)
	}
	return err
}

func (c *Client) streamRequest(ctx context.Context, api string, headers http.Header, path string, body object, consume func([]byte) (bool, error)) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	timer := time.AfterFunc(c.idleTimeout, func() { cancel(fmt.Errorf("provider timed out waiting for data after %s", c.idleTimeout)) })
	defer timer.Stop()
	resp, err := c.post(ctx, api, headers, path, body)
	timer.Stop()
	if err == nil {
		defer resp.Body.Close()
		err = readEvents(idleReader{resp.Body, timer, c.idleTimeout}, consume)
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

// Only time spent waiting for the network counts, including SSE heartbeats.
// A slow event consumer or a long, active response does not expire.
type idleReader struct {
	reader  io.Reader
	timer   *time.Timer
	timeout time.Duration
}

func (r idleReader) Read(p []byte) (int, error) {
	r.timer.Reset(r.timeout)
	defer r.timer.Stop()
	return r.reader.Read(p)
}

type httpModelError struct {
	status      int
	api, detail string
}

func (e *httpModelError) Error() string {
	return fmt.Sprintf("%s HTTP %d: %s", e.api, e.status, strings.TrimSpace(e.detail))
}
func (e *httpModelError) missingPreviousResponse() bool {
	if e.status != 400 && e.status != 404 {
		return false
	}
	var payload struct{ Error struct{ Code, Param string } }
	if json.Unmarshal([]byte(e.detail), &payload) != nil {
		return false
	}
	return payload.Error.Code == "previous_response_not_found" || (payload.Error.Param == "previous_response_id" && e.status == 404)
}

// Gateways can select tenants by API key or by custom request headers. Hash
// the endpoint and the final headers used on the wire, including overrides.
func replayOrigin(base string, headers http.Header) string {
	hash := sha256.New()
	io.WriteString(hash, base+"\n")
	headers.Write(hash) // Canonical HTTP serialization orders the header names.
	return hex.EncodeToString(hash.Sum(nil))
}

func (c *Client) requestHeaders(model llm.Model, opts llm.StreamOptions) http.Header {
	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	headers.Set("Accept", "text/event-stream")
	key := cmp.Or(opts.APIKey, c.key)
	if model.API == Anthropic {
		headers.Set("anthropic-version", "2023-06-01")
		if key != "" {
			headers.Set("x-api-key", key)
		}
	} else if key != "" {
		headers.Set("Authorization", "Bearer "+key)
	}
	for k, v := range model.Headers {
		headers.Set(k, v)
	}
	for k, v := range opts.ExtraHeaders {
		headers.Set(k, v)
	}
	return headers
}

func (c *Client) post(ctx context.Context, api string, headers http.Header, path string, body object) (*http.Response, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header = headers
	// Never forward a connection's credentials to a redirect destination.
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		return nil, &httpModelError{status: resp.StatusCode, detail: string(b), api: api}
	}
	return resp, nil
}

// readEvents dispatches complete SSE records, including multi-line data.
// A clean HTTP EOF alone cannot confirm that a generation completed.
func readEvents(r io.Reader, consume func([]byte) (bool, error)) error {
	scanner := bufio.NewScanner(r)
	const maxRecord = 16 << 20
	scanner.Buffer(make([]byte, 4096), maxRecord)
	var data []byte
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			if len(data) == 0 {
				continue
			}
			done, err := consume(data[:len(data)-1])
			if err != nil || done {
				return err
			}
			data = data[:0]
			continue
		}
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		value := bytes.TrimPrefix(line[5:], []byte(" "))
		if len(data)+len(value)+1 > maxRecord {
			return errors.New("SSE record too large")
		}
		data = append(data, value...)
		data = append(data, '\n')
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func newStream(ctx context.Context, out chan llm.StreamEvent, m llm.Model) *stream {
	return &stream{ctx: ctx, out: out, blocks: make(map[blockKey]*block), message: llm.AssistantMessage{API: m.API, Provider: m.Provider, Model: m.ID, Timestamp: time.Now()}}
}
