package projectmetricshttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// prometheusClient is the concrete PrometheusQueryClient (J-18 T1.2). It executes
// Prometheus `query_range` over HTTP, structurally mirroring the api/internal/logs/loki
// client. Errors are SCRUBBED — the PromQL (which carries tenant_id + project
// labels) is never echoed into an error or log.
type prometheusClient struct {
	baseURL    string
	httpClient *http.Client
}

// NewPrometheusClient builds a client against a Prometheus HTTP API root, e.g.
// "http://prometheus.monitoring:9090". A nil httpClient gets a default with a
// bounded 10s timeout (the handler additionally applies a per-request 5s ctx
// timeout — the tighter of the two wins).
func NewPrometheusClient(baseURL string, httpClient *http.Client) PrometheusQueryClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}
	return &prometheusClient{
		baseURL:    strings.TrimRight(baseURL, "/"),
		httpClient: httpClient,
	}
}

// PrometheusUnreachableError is a query that got no HTTP answer: the name did not
// resolve, the connection was refused or reset. Cause never carries the request URL.
type PrometheusUnreachableError struct {
	Cause error
}

func (e *PrometheusUnreachableError) Error() string {
	return fmt.Sprintf("prometheus: unreachable: %v", e.Cause)
}

func (e *PrometheusUnreachableError) Unwrap() error { return e.Cause }

// PrometheusResponseError is an HTTP answer that is not a query result: a status other
// than 200 (a Prometheus agent refuses every query) or a body that does not decode.
// BodyExcerpt is the start of the body with the query and its label values redacted.
type PrometheusResponseError struct {
	StatusCode  int
	BodyExcerpt string
}

func (e *PrometheusResponseError) Error() string {
	return fmt.Sprintf("prometheus: unexpected response, status %d: %s", e.StatusCode, e.BodyExcerpt)
}

// maxBodyExcerpt bounds how much of an error body reaches a log line.
const maxBodyExcerpt = 512

var promQLStringLiteral = regexp.MustCompile(`"((?:[^"\\]|\\.)*)"`)

// scrubbedExcerpt reads the start of an error body and redacts the query and every
// string literal in it (tenant_id, project, environment), which Prometheus may echo.
func scrubbedExcerpt(body io.Reader, promQL string) string {
	// Read well past the excerpt and cut after redacting, so a label value the cut would
	// split is still whole when it is redacted.
	raw, _ := io.ReadAll(io.LimitReader(body, 4*maxBodyExcerpt))
	excerpt := strings.TrimSpace(string(raw))
	// A JSON body holds the query JSON-escaped; read the error out of it first.
	var apiErr struct {
		ErrorType string `json:"errorType"`
		Error     string `json:"error"`
	}
	if json.Unmarshal(raw, &apiErr) == nil && apiErr.Error != "" {
		excerpt = strings.TrimSpace(apiErr.ErrorType + ": " + apiErr.Error)
	}
	excerpt = strings.ReplaceAll(excerpt, promQL, "<query>")
	for _, m := range promQLStringLiteral.FindAllStringSubmatch(promQL, -1) {
		if m[1] != "" {
			excerpt = strings.ReplaceAll(excerpt, m[1], "<redacted>")
		}
	}
	if len(excerpt) > maxBodyExcerpt {
		excerpt = strings.ToValidUTF8(excerpt[:maxBodyExcerpt], "")
	}
	return excerpt
}

func (c *prometheusClient) QueryRange(ctx context.Context, promQL string, startUnix, endUnix int64, stepSeconds int) ([]PrometheusDataPoint, error) {
	params := url.Values{}
	params.Set("query", promQL)
	params.Set("start", strconv.FormatInt(startUnix, 10))
	params.Set("end", strconv.FormatInt(endUnix, 10))
	params.Set("step", strconv.Itoa(stepSeconds))
	reqURL := c.baseURL + "/api/v1/query_range?" + params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, fmt.Errorf("prometheus: request build failed")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		// Context cancellation/deadline surfaces here — return it verbatim so
		// the handler can map it to 504.
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// A *url.Error names the request URL, query included; its cause does not.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return nil, &PrometheusUnreachableError{Cause: err}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, &PrometheusResponseError{
			StatusCode:  resp.StatusCode,
			BodyExcerpt: scrubbedExcerpt(resp.Body, promQL),
		}
	}

	var pr struct {
		Data struct {
			Result []struct {
				Values [][2]json.RawMessage `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
		return nil, &PrometheusResponseError{StatusCode: resp.StatusCode, BodyExcerpt: "body is not a query_range result: " + err.Error()}
	}
	// Empty result (project < 24h old, no series) is NOT an error — the handler
	// maps a nil/empty slice to `{ status: "collecting" }`.
	if len(pr.Data.Result) == 0 {
		return nil, nil
	}

	// A per-project/tenant query yields a single series; take the first.
	raw := pr.Data.Result[0].Values
	out := make([]PrometheusDataPoint, 0, len(raw))
	for _, v := range raw {
		// Prometheus value pair: v[0] = timestamp (number, unix seconds),
		// v[1] = value (string, e.g. "0.99").
		var ts float64
		if err := json.Unmarshal(v[0], &ts); err != nil {
			continue
		}
		var valStr string
		if err := json.Unmarshal(v[1], &valStr); err != nil {
			continue
		}
		val, err := strconv.ParseFloat(valStr, 64)
		if err != nil {
			continue
		}
		// loop-runtime#180: Prometheus serializes NaN/Inf as "NaN"/"+Inf"/"-Inf", which
		// ParseFloat accepts WITHOUT error. A non-finite sample (e.g. error_rate
		// 0/0 for an idle-but-has-history tenant) is never a displayable metric
		// value — drop it so an all-non-finite series collapses to empty and the
		// handler reports "collecting" instead of surfacing "NaN%".
		if math.IsNaN(val) || math.IsInf(val, 0) {
			continue
		}
		out = append(out, PrometheusDataPoint{Timestamp: int64(ts), Value: val})
	}
	return out, nil
}
