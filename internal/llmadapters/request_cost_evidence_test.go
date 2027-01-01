package llmadapters

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/open-cli-collective/codereview-cli/internal/llm"
)

const costWire = `{"id":"resp-synthetic","model":"observed-model","service_tier":"priority","status":"completed","usage":{"input_tokens":10,"output_tokens":3,"total_tokens":13,"input_tokens_details":{"cached_tokens":2,"cache_write_tokens":0}},"output_text":"{\"ok\":true}"}`

type costRoundTrip func(*http.Request) (*http.Response, error)

func (f costRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func costBodyAdapter(t *testing.T, status int, body io.ReadCloser) *APIAdapter {
	t.Helper()
	a, err := newAPIAdapter(apiOpenAI, APIOptions{APIKey: "synthetic-test-key", HTTPClient: &http.Client{Transport: costRoundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Status: fmt.Sprint(status), Body: body, Header: make(http.Header)}, nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	return a
}
func oneCostAttempt(t *testing.T, r Response) llm.RequestCostAttempt {
	t.Helper()
	if r.RequestCostEvidence == nil || len(r.RequestCostEvidence.Attempts) != 1 {
		t.Fatalf("missing bounded receipt: %#v", r.RequestCostEvidence)
	}
	return r.RequestCostEvidence.Attempts[0]
}

func TestOpenAIRequestCostRetainsUsageAndObservedIdentity(t *testing.T) {
	a := costBodyAdapter(t, 200, io.NopCloser(strings.NewReader(costWire)))
	_, response, err := a.execute(context.Background(), Request{Model: "requested-model", Fast: true})
	if err != nil {
		t.Fatal(err)
	}
	r := oneCostAttempt(t, response)
	if r.RequestedModel != "requested-model" || *r.ObservedModel != "observed-model" || *r.RequestedServiceTier != "fast" || *r.ObservedServiceTier != "priority" || *r.Usage.CacheWriteTokens != 0 {
		t.Fatalf("collapsed request/delivered values: %#v", r)
	}
	if r.TransportMode != "opaque" || response.RequestCostEvidence.AttemptCountExact {
		t.Fatal("injected client gained ownership")
	}
	*r.Usage.InputTokens = 999
	if *response.RequestCostEvidence.Attempts[0].Usage.InputTokens != 999 {
		t.Fatal("unexpected local pointer semantics")
	}
	clone := llm.CloneRequestCostEvidence(response.RequestCostEvidence)
	*clone.Attempts[0].Usage.InputTokens = 1
	if *response.RequestCostEvidence.Attempts[0].Usage.InputTokens != 999 {
		t.Fatal("detached copy aliases evidence")
	}
}

func TestOpenAIRequestCostInvalidCountersMissingNullAndDuplicateFields(t *testing.T) {
	for _, value := range []string{`null`, `-1`, `10.5`, `"10"`, `true`, `[]`, `9223372036854775808`} {
		body := strings.Replace(costWire, `"cache_write_tokens":0`, `"cache_write_tokens":`+value, 1)
		a := costBodyAdapter(t, 200, io.NopCloser(strings.NewReader(body)))
		_, response, _ := a.execute(context.Background(), Request{Model: "request"})
		r := oneCostAttempt(t, response)
		if r.Usage == nil || *r.Usage.InputTokens != 10 || !slices.Contains(r.Issues, llm.CostGapUsage) {
			t.Fatalf("invalid counter erased safe usage or became eligible: %s %#v", value, r)
		}
		if value == `-1` && (r.Usage.CacheWriteTokens == nil || *r.Usage.CacheWriteTokens != -1) {
			t.Fatal("negative observation not retained")
		}
		if value != `-1` && r.Usage.CacheWriteTokens != nil {
			t.Fatal("invalid/null counter manufactured a value")
		}
	}
	for _, body := range []string{
		strings.Replace(costWire, `"usage":{`, `"usage":null,"ignored_usage":{`, 1),
		strings.Replace(costWire, `"input_tokens_details":{`, `"input_tokens_details":null,"ignored_details":{`, 1),
		strings.Replace(costWire, `"cache_write_tokens":0`, `"cache_write_tokens":0,"cache_write_tokens":1`, 1),
		strings.Replace(costWire, `"id":"resp-synthetic"`, `"id":"first","id":"second"`, 1),
		strings.Replace(costWire, `"input_tokens":10`, `"input_tokens":10,"input_tokens":11`, 1),
		strings.Replace(costWire, `"cached_tokens":2`, `"cached_tokens":11`, 1),
		strings.Replace(costWire, `"total_tokens":13`, `"total_tokens":14`, 1),
	} {
		a := costBodyAdapter(t, 200, io.NopCloser(strings.NewReader(body)))
		_, response, _ := a.execute(context.Background(), Request{Model: "request"})
		r := oneCostAttempt(t, response)
		if !slices.Contains(r.Issues, llm.CostGapUsage) && !slices.Contains(r.Issues, llm.CostGapDuplicate) {
			t.Fatalf("malformed evidence became eligible: %#v", r)
		}
	}
}

func TestOpenAIRequestCostNoTextMalformedOutputAndErrorStatus(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		bodyState  string
	}{
		{"completed refusal", strings.Replace(costWire, `"output_text":"{\"ok\":true}"`, `"output":[{"type":"message","content":[{"type":"refusal","refusal":"synthetic-secret-canary"}]}]`, 1), 200, "complete"},
		{"incomplete", strings.Replace(strings.Replace(costWire, `"status":"completed"`, `"status":"incomplete"`, 1), `"output_text":"{\"ok\":true}"`, `"output":[]`, 1), 200, "complete"},
		{"output shape", strings.Replace(costWire, `"output_text":"{\"ok\":true}"`, `"output":42`, 1), 200, "complete"},
		{"HTTP error", costWire, 429, "complete"},
		{"truncated", costWire[:len(costWire)-1], 200, "malformed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := costBodyAdapter(t, tc.status, io.NopCloser(strings.NewReader(tc.body)))
			_, response, err := a.execute(context.Background(), Request{Model: "request"})
			if err == nil {
				t.Fatal("task error converted to success")
			}
			r := oneCostAttempt(t, response)
			if r.BodyState != tc.bodyState || *r.HTTPStatus != tc.status {
				t.Fatalf("receipt=%#v", r)
			}
			if response.Usage != (Usage{}) {
				t.Fatalf("failed output changed compatibility usage: %#v", response.Usage)
			}
			if tc.bodyState == "complete" && (r.Usage == nil || *r.Usage.InputTokens != 10) {
				t.Fatal("no-text/error discarded usage")
			}
			if tc.bodyState != "complete" && r.Usage != nil {
				t.Fatal("malformed JSON prefix scraped")
			}
			encoded, _ := json.Marshal(response.RequestCostEvidence)
			if strings.Contains(string(encoded), "synthetic-secret-canary") {
				t.Fatal("refusal text leaked into cost evidence")
			}
		})
	}
}

type failingCostBody struct{}

func (failingCostBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (failingCostBody) Close() error             { return nil }
func TestOpenAIRequestCostTransportBodyLimitAndCancellation(t *testing.T) {
	for _, tc := range []struct {
		body  io.ReadCloser
		state string
	}{{failingCostBody{}, "read_error"}, {io.NopCloser(strings.NewReader(strings.Repeat("x", apiResponseLogLimit+1))), "over_limit"}} {
		a := costBodyAdapter(t, 200, tc.body)
		_, r, err := a.execute(context.Background(), Request{Model: "request"})
		if err == nil {
			t.Fatal("body error lost")
		}
		receipt := oneCostAttempt(t, r)
		if receipt.BodyState != tc.state || receipt.Dispatch != "possibly_dispatched" || receipt.Usage != nil {
			t.Fatalf("receipt=%#v", receipt)
		}
	}
	var calls atomic.Int32
	a, err := newAPIAdapter(apiOpenAI, APIOptions{APIKey: "synthetic-test-key", HTTPClient: &http.Client{Transport: costRoundTrip(func(*http.Request) (*http.Response, error) { calls.Add(1); return nil, context.DeadlineExceeded })}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, r, _ := a.execute(ctx, Request{Model: "request"})
	if calls.Load() != 0 || oneCostAttempt(t, r).Dispatch != "not_dispatched" {
		t.Fatal("pre-Do cancel dispatched")
	}
	_, r, _ = a.execute(context.Background(), Request{Model: "request"})
	if calls.Load() != 1 || oneCostAttempt(t, r).Dispatch != "possibly_dispatched" {
		t.Fatal("Do error incorrectly free")
	}
	ctx, cancel = context.WithCancel(context.Background())
	a.httpClient = &http.Client{Transport: costRoundTrip(func(*http.Request) (*http.Response, error) {
		cancel()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(costWire)), Header: make(http.Header)}, nil
	})}
	_, r, _ = a.execute(ctx, Request{Model: "request"})
	if oneCostAttempt(t, r).Usage == nil {
		t.Fatal("complete response lost on cancellation")
	}
}

// This _test.go-only assembly seam redirects the adapter-owned standard TLS
// transport to a synthetic local server. No production HTTPClient trust toggle
// is exposed, and arbitrary injected clients remain opaque.
func ownedCostTestAdapter(t *testing.T, handler http.Handler) (*APIAdapter, *httptest.Server) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	a, err := newAPIAdapter(apiOpenAI, APIOptions{APIKey: "synthetic-test-key"})
	if err != nil {
		t.Fatal(err)
	}
	transport := a.ownedOpenAIClient.Transport.(*http.Transport)
	transport.Proxy = nil // Route this synthetic owned-transport fixture locally even when HTTPS_PROXY is set.
	pool := x509.NewCertPool()
	pool.AddCert(server.Certificate())
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, ServerName: server.Certificate().DNSNames[0], MinVersion: tls.VersionTLS12}
	transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
	}
	t.Cleanup(transport.CloseIdleConnections)
	return a, server
}
func TestOpenAIOwnedClientStopsRedirectsAndHasNoReplayBody(t *testing.T) {
	for _, status := range []int{301, 302, 303, 307, 308} {
		var calls atomic.Int32
		a, _ := ownedCostTestAdapter(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			w.Header().Set("Location", "https://api.openai.com/again")
			w.WriteHeader(status)
		}))
		_, response, err := a.execute(context.Background(), Request{Model: "requested", Prompt: "synthetic"})
		if err == nil || calls.Load() != 1 {
			t.Fatalf("redirect %d calls=%d err=%v", status, calls.Load(), err)
		}
		r := oneCostAttempt(t, response)
		if r.TransportMode != "single_send_v1" || r.EndpointKind != "official_global" {
			t.Fatal("owned transport classification missing")
		}
	}
	a, _ := ownedCostTestAdapter(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, costWire)
	}))
	// Observe the owned request immediately before it reaches the transport.
	original := a.httpClient.Transport
	a.httpClient.Transport = costRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.GetBody != nil {
			t.Error("owned client exposed a replayable body")
		}
		return original.RoundTrip(r)
	})
	_, response, err := a.execute(context.Background(), Request{Model: "requested"})
	if err != nil || oneCostAttempt(t, response).TransportMode != "single_send_v1" {
		t.Fatalf("owned request: %v", err)
	}
}

func TestOpenAIInjectedClientRetainsRedirectPolicy(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var calls atomic.Int32
			a, _ := ownedCostTestAdapter(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil || r.Method != http.MethodPost || !strings.Contains(string(body), "test-input") {
					t.Errorf("redirect lost POST body: method=%s err=%v", r.Method, err)
				}
				if r.URL.Path != "/target" {
					w.Header().Set("Location", "/target")
					w.WriteHeader(status)
					return
				}
				_, _ = io.WriteString(w, costWire)
			}))
			// The local transport intercepts the canonical URL. The injected
			// client follows the redirect, so the response source is unverified.
			a.httpClient = &http.Client{Transport: a.httpClient.Transport}
			_, response, err := a.execute(context.Background(), Request{Model: "requested", Prompt: "test-input"})
			if err != nil || calls.Load() != 2 {
				t.Fatalf("calls=%d err=%v", calls.Load(), err)
			}
			attempt := oneCostAttempt(t, response)
			if attempt.EndpointKind != "custom_or_unverified" || attempt.TransportMode != "opaque" || response.RequestCostEvidence.AttemptCountExact {
				t.Fatal("injected transport acquired single-send provenance")
			}
		})
	}
}

func TestOpenAICostEnvelopeUnknownFieldsAndUnsafeValues(t *testing.T) {
	for _, field := range []string{"id", "model", "service_tier", "status"} {
		var body map[string]json.RawMessage
		if json.Unmarshal([]byte(costWire), &body) != nil {
			t.Fatal("fixture")
		}
		delete(body, field)
		body["unknown_future"] = json.RawMessage(`{"any":[1,2,3]}`)
		encoded, _ := json.Marshal(body)
		a := costBodyAdapter(t, 200, io.NopCloser(strings.NewReader(string(encoded))))
		_, response, _ := a.execute(context.Background(), Request{Model: "requested"})
		r := oneCostAttempt(t, response)
		if len(r.Issues) == 0 || r.Usage == nil {
			t.Fatal("unknown fields discarded known usage or missing identity inferred")
		}
	}
	for _, unsafe := range []string{strings.Repeat("x", 257), "model\nsecret", "model\x00secret"} {
		encoded, _ := json.Marshal(unsafe)
		body := strings.Replace(costWire, `"observed-model"`, string(encoded), 1)
		a := costBodyAdapter(t, 200, io.NopCloser(strings.NewReader(body)))
		_, response, _ := a.execute(context.Background(), Request{Model: "requested"})
		if oneCostAttempt(t, response).ObservedModel != nil {
			t.Fatal("unsafe identity retained/truncated")
		}
	}
	if officialResponsesEndpoint("https://api.openai.com/v1/responses?secret=x") || officialResponsesEndpoint("https://gateway.example/v1/responses") || officialResponsesEndpoint("http://api.openai.com/v1/responses") {
		t.Fatal("unverified route qualified")
	}
}

func TestOpenAIRequestCostEachMissingOrNullCounterRemainsUnknown(t *testing.T) {
	for _, field := range []string{"input_tokens", "output_tokens", "cached_tokens", "cache_write_tokens"} {
		for _, missing := range []bool{false, true} {
			var body map[string]any
			if err := json.Unmarshal([]byte(costWire), &body); err != nil {
				t.Fatal(err)
			}
			usage := body["usage"].(map[string]any)
			target := usage
			if field == "cached_tokens" || field == "cache_write_tokens" {
				target = usage["input_tokens_details"].(map[string]any)
			}
			if missing {
				delete(target, field)
			} else {
				target[field] = nil
			}
			encoded, _ := json.Marshal(body)
			a := costBodyAdapter(t, 200, io.NopCloser(strings.NewReader(string(encoded))))
			_, response, _ := a.execute(context.Background(), Request{Model: "request"})
			receipt := oneCostAttempt(t, response)
			if receipt.Usage == nil || !slices.Contains(receipt.Issues, llm.CostGapUsage) {
				t.Fatalf("%s absence manufactured zero", field)
			}
			u := receipt.Usage
			counters := map[string]*int64{"input_tokens": u.InputTokens, "output_tokens": u.OutputTokens, "cached_tokens": u.CacheReadTokens, "cache_write_tokens": u.CacheWriteTokens}
			if counters[field] != nil {
				t.Fatalf("missing=%v: %s should be unknown", missing, field)
			}
		}
	}
}
func TestOpenAIRequestCostConstructionAndUnknownDeliveredTier(t *testing.T) {
	a := costBodyAdapter(t, 200, io.NopCloser(strings.NewReader(costWire)))
	_, response, err := a.execute(nil, Request{Model: "request"}) //nolint:staticcheck // SA1012: nil deliberately tests request-construction failure before dispatch.
	if err == nil || oneCostAttempt(t, response).Dispatch != "not_dispatched" {
		t.Fatal("construction failure dispatched")
	}
	body := strings.Replace(costWire, `"service_tier":"priority"`, `"service_tier":"future-tier"`, 1)
	a = costBodyAdapter(t, 200, io.NopCloser(strings.NewReader(body)))
	_, response, err = a.execute(context.Background(), Request{Model: "request"})
	if err != nil {
		t.Fatal(err)
	}
	receipt := oneCostAttempt(t, response)
	if receipt.ObservedServiceTier != nil || !slices.Contains(receipt.Issues, llm.CostGapIdentity) {
		t.Fatal("unknown delivered tier retained or gap missing")
	}
}
func TestOpenAIOwnedExplicitRetryProducesIndependentReceipts(t *testing.T) {
	var calls atomic.Int32
	a, _ := ownedCostTestAdapter(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"error":{"message":"synthetic transient"}}`)
			return
		}
		_, _ = io.WriteString(w, costWire)
	}))
	result, err := llm.RunStructuredWithSessionResume(context.Background(), a, "", Request{Model: "requested"}, func(b []byte) (bool, error) {
		var payload struct {
			OK bool `json:"ok"`
		}
		err := json.Unmarshal(b, &payload)
		return payload.OK, err
	})
	if err != nil || !result.Value || calls.Load() != 2 || len(result.Response.RequestCostEvidence.Attempts) != 2 {
		t.Fatalf("explicit retry err=%v history=%#v", err, result.Response.RequestCostEvidence)
	}
	if !slices.Contains(result.Response.RequestCostEvidence.Attempts[0].Issues, llm.CostGapDispatch) {
		t.Fatal("HTTP error erased by later success")
	}
}

func TestOpenAIRequestCostUnicodeIdentityIsNeverReplaced(t *testing.T) {
	for _, raw := range []string{`"\ud800"`, `"\udc00"`, `"\ud800\u0041"`} {
		body := strings.Replace(costWire, `"observed-model"`, raw, 1)
		a := costBodyAdapter(t, 200, io.NopCloser(strings.NewReader(body)))
		_, response, _ := a.execute(context.Background(), Request{Model: "request"})
		receipt := oneCostAttempt(t, response)
		if receipt.ObservedModel != nil || receipt.Usage == nil || !slices.Contains(receipt.Issues, llm.CostGapIdentity) {
			t.Fatal("surrogate changed identity or erased unrelated usage")
		}
	}
	body := strings.Replace(costWire, `"observed-model"`, "\"\xff\"", 1)
	a := costBodyAdapter(t, 200, io.NopCloser(strings.NewReader(body)))
	_, response, _ := a.execute(context.Background(), Request{Model: "request"})
	receipt := oneCostAttempt(t, response)
	if receipt.BodyState != "malformed" || receipt.ObservedModel != nil || receipt.Usage != nil {
		t.Fatal("invalid UTF-8 whole document prefix parsed")
	}
}

func TestOpenAICostAliasesCannotDisagreeWithAcceptedResponse(t *testing.T) {
	for _, tc := range []struct {
		name, old, replacement string
		unknown                func(llm.RequestCostAttempt) bool
	}{
		{"id", `"id":"resp-synthetic"`, `"id":"resp-synthetic","ID":"other"`, func(a llm.RequestCostAttempt) bool { return a.ProviderResponseID == nil }},
		{"model", `"model":"observed-model"`, `"MODEL":"other","model":"observed-model"`, func(a llm.RequestCostAttempt) bool { return a.ObservedModel == nil }},
		{"usage", `"usage":`, `"USAGE":{},"usage":`, func(a llm.RequestCostAttempt) bool { return a.Usage == nil }},
		{"input", `"input_tokens":10`, `"input_tokens":10,"INPUT_TOKENS":12`, func(a llm.RequestCostAttempt) bool { return a.Usage != nil && a.Usage.InputTokens == nil }},
		{"cache", `"cached_tokens":2`, `"cached_tokens":2,"CACHED_TOKENS":3`, func(a llm.RequestCostAttempt) bool { return a.Usage != nil && a.Usage.CacheReadTokens == nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := strings.Replace(costWire, tc.old, tc.replacement, 1)
			a := costBodyAdapter(t, 200, io.NopCloser(strings.NewReader(body)))
			_, r, err := a.execute(context.Background(), Request{Model: "requested"})
			if err != nil || string(r.StructuredOutput) != `{"ok":true}` {
				t.Fatalf("response acceptance changed: %v", err)
			}
			attempt := oneCostAttempt(t, r)
			if !tc.unknown(attempt) || !slices.Contains(attempt.Issues, llm.CostGapDuplicate) {
				t.Fatalf("ambiguous observation: %#v", attempt)
			}
		})
	}
}

func TestOpenAIRequestCostDropsFreeFormIdentity(t *testing.T) {
	body := strings.NewReplacer("resp-synthetic", "canary private text", "observed-model", "https://canary.invalid/model", "priority", "https://canary.invalid/tier", "completed", "canary").Replace(costWire)
	a := costBodyAdapter(t, 200, io.NopCloser(strings.NewReader(body)))
	_, response, _ := a.execute(context.Background(), Request{Model: "request"})
	receipt := oneCostAttempt(t, response)
	b, err := json.Marshal(response.RequestCostEvidence)
	if err != nil || strings.Contains(string(b), "canary") || receipt.Usage == nil || !slices.Contains(receipt.Issues, llm.CostGapIdentity) {
		t.Fatal("invalid envelope identity retained or usage lost")
	}
}

func TestOpenAIRequestCostDropsEchoedCredential(t *testing.T) {
	body := strings.NewReplacer("resp-synthetic", "resp-synthetic-test-key", "observed-model", "synthetic-test-key").Replace(costWire)
	a := costBodyAdapter(t, 200, io.NopCloser(strings.NewReader(body)))
	_, response, err := a.execute(context.Background(), Request{Model: "request"})
	if err != nil {
		t.Fatal(err)
	}
	receipt := oneCostAttempt(t, response)
	b, err := json.Marshal(response.RequestCostEvidence)
	if err != nil || strings.Contains(string(b), a.apiKey) || receipt.ProviderResponseID != nil || receipt.ObservedModel != nil || receipt.Usage == nil || !slices.Contains(receipt.Issues, llm.CostGapIdentity) {
		t.Fatal("echoed credential retained or usage lost")
	}
}

func TestOpenAIRequestCostProxyRouteIsUnverified(t *testing.T) {
	a, err := newAPIAdapter(apiOpenAI, APIOptions{APIKey: "synthetic-test-key"})
	if err != nil {
		t.Fatal(err)
	}
	tr := a.ownedOpenAIClient.Transport.(*http.Transport)
	tr.Proxy = http.ProxyURL(&url.URL{Scheme: "http", Host: "proxy.invalid:8080"})
	var routed atomic.Bool
	tr.DialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
		routed.Store(addr == "proxy.invalid:8080")
		return nil, fmt.Errorf("synthetic stop")
	}
	_, response, err := a.execute(context.Background(), Request{Model: "requested"})
	if err == nil || !routed.Load() || oneCostAttempt(t, response).EndpointKind != "custom_or_unverified" {
		t.Fatal("proxy support or endpoint provenance lost")
	}
}
