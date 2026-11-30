package odata

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"
)

const (
	maxResponseBodyBytes = 64 << 20 // 64 MiB safety cap
	userAgentValue       = "onebase-odata-go/1.0"
)

// Client defines the contract for interacting with a 1C:Enterprise OData REST API.
type Client interface {
	GetList(ctx context.Context, entity string, query *QueryOptions, dest any) error
	GetByGUID(ctx context.Context, entity, guid string, dest any) error
	Create(ctx context.Context, entity string, payload any, dest any) error
	Update(ctx context.Context, entity, guid string, payload any, dest any) error
	Delete(ctx context.Context, entity, guid string) error
	MarkForDeletion(ctx context.Context, entity, guid string) error
	PostDocument(ctx context.Context, entity, guid string) error
	UnpostDocument(ctx context.Context, entity, guid string) error
}

// ODataClient is the standard net/http implementation of Client for 1C:Enterprise 8 OData.
type ODataClient struct {
	baseURL     *url.URL
	username    string
	password    string
	httpClient  *http.Client
	maxRetries  int
	baseBackoff time.Duration
	maxBackoff  time.Duration
	softDelete  bool
	logger      *slog.Logger
}

var _ Client = (*ODataClient)(nil)

// NewClient constructs a new ODataClient from Config and functional Options.
func NewClient(cfg Config, opts ...Option) (*ODataClient, error) {
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	rawBase := strings.TrimSpace(cfg.BaseURL)
	if rawBase == "" {
		return nil, fmt.Errorf("%w: BaseURL is required", ErrInvalidConfig)
	}

	parsedURL, err := url.Parse(rawBase)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid BaseURL: %v", ErrInvalidConfig, err)
	}
	if (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return nil, fmt.Errorf("%w: BaseURL must have http/https scheme and host", ErrInvalidConfig)
	}
	// Strip any embedded credentials from BaseURL to prevent accidental leakage in logs.
	parsedURL.User = nil
	parsedURL.RawQuery = ""
	parsedURL.Fragment = ""

	if cfg.Timeout <= 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.MaxRetries < 0 {
		return nil, fmt.Errorf("%w: MaxRetries must be non-negative", ErrInvalidConfig)
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = defaultBaseBackoff
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = defaultMaxBackoff
	}
	if cfg.MaxBackoff < cfg.BaseBackoff {
		cfg.MaxBackoff = cfg.BaseBackoff
	}

	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		transport := cfg.Transport
		if transport == nil {
			transport = newDefaultTransport()
		}
		httpClient = &http.Client{
			Timeout:   cfg.Timeout,
			Transport: transport,
		}
	}

	return &ODataClient{
		baseURL:     parsedURL,
		username:    cfg.Username,
		password:    cfg.Password,
		httpClient:  httpClient,
		maxRetries:  cfg.MaxRetries,
		baseBackoff: cfg.BaseBackoff,
		maxBackoff:  cfg.MaxBackoff,
		softDelete:  cfg.SoftDelete,
		logger:      logger,
	}, nil
}

type listEnvelope struct {
	Value json.RawMessage `json:"value"`
}

// GetList fetches a collection of entities and unmarshals the OData "value" array into dest.
func (c *ODataClient) GetList(ctx context.Context, entity string, query *QueryOptions, dest any) error {
	if err := validateEntityName(entity); err != nil {
		return err
	}
	if err := validateDestination(dest); err != nil {
		return err
	}

	targetURL := c.buildURL(entity, "", "", query)
	_, body, err := c.doWithRetry(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}

	var env listEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		return fmt.Errorf("odata: failed to decode response envelope: %w", err)
	}
	if len(env.Value) == 0 || string(bytes.TrimSpace(env.Value)) == "null" {
		return nil
	}
	if err := json.Unmarshal(env.Value, dest); err != nil {
		return fmt.Errorf("odata: failed to decode response value: %w", err)
	}
	return nil
}

// GetByGUID fetches a single entity by its Ref_Key GUID and unmarshals it into dest.
func (c *ODataClient) GetByGUID(ctx context.Context, entity, guid string, dest any) error {
	if err := validateEntityName(entity); err != nil {
		return err
	}
	normalizedGUID, err := validateNonEmptyGUID(guid)
	if err != nil {
		return err
	}
	if err := validateDestination(dest); err != nil {
		return err
	}

	targetURL := c.buildURL(entity, normalizedGUID, "", nil)
	_, body, err := c.doWithRetry(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return err
	}

	if err := json.Unmarshal(body, dest); err != nil {
		return fmt.Errorf("odata: failed to decode entity response: %w", err)
	}
	return nil
}

// Create creates a new entity via POST and optionally unmarshals the created entity into dest.
func (c *ODataClient) Create(ctx context.Context, entity string, payload any, dest any) error {
	if err := validateEntityName(entity); err != nil {
		return err
	}
	if dest != nil {
		if err := validateDestination(dest); err != nil {
			return err
		}
	}

	reqBody, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("odata: failed to marshal create payload: %w", err)
	}

	targetURL := c.buildURL(entity, "", "", nil)
	status, body, err := c.doWithRetry(ctx, http.MethodPost, targetURL, reqBody)
	if err != nil {
		return err
	}

	return unmarshalOptionalBody(status, body, dest)
}

// Update partially updates an existing entity via PATCH and optionally unmarshals the response into dest.
func (c *ODataClient) Update(ctx context.Context, entity, guid string, payload any, dest any) error {
	if err := validateEntityName(entity); err != nil {
		return err
	}
	normalizedGUID, err := validateNonEmptyGUID(guid)
	if err != nil {
		return err
	}
	if dest != nil {
		if err := validateDestination(dest); err != nil {
			return err
		}
	}

	reqBody, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("odata: failed to marshal update payload: %w", err)
	}

	targetURL := c.buildURL(entity, normalizedGUID, "", nil)
	status, body, err := c.doWithRetry(ctx, http.MethodPatch, targetURL, reqBody)
	if err != nil {
		return err
	}

	return unmarshalOptionalBody(status, body, dest)
}

// Delete removes an entity using HTTP DELETE, or marks it for deletion via PATCH when SoftDelete is enabled.
func (c *ODataClient) Delete(ctx context.Context, entity, guid string) error {
	if c.softDelete {
		return c.MarkForDeletion(ctx, entity, guid)
	}
	if err := validateEntityName(entity); err != nil {
		return err
	}
	normalizedGUID, err := validateNonEmptyGUID(guid)
	if err != nil {
		return err
	}

	targetURL := c.buildURL(entity, normalizedGUID, "", nil)
	_, _, err = c.doWithRetry(ctx, http.MethodDelete, targetURL, nil)
	return err
}

// MarkForDeletion sets DeletionMark=true on a 1C entity via PATCH.
func (c *ODataClient) MarkForDeletion(ctx context.Context, entity, guid string) error {
	return c.Update(ctx, entity, guid, map[string]bool{"DeletionMark": true}, nil)
}

// PostDocument conducts (posts) a 1C document via POST to Document_Name(guid'...')/Post().
func (c *ODataClient) PostDocument(ctx context.Context, entity, guid string) error {
	return c.executeDocumentAction(ctx, entity, guid, "Post()")
}

// UnpostDocument cancels posting of a 1C document via POST to Document_Name(guid'...')/Unpost().
func (c *ODataClient) UnpostDocument(ctx context.Context, entity, guid string) error {
	return c.executeDocumentAction(ctx, entity, guid, "Unpost()")
}

func (c *ODataClient) executeDocumentAction(ctx context.Context, entity, guid, action string) error {
	if err := validateEntityName(entity); err != nil {
		return err
	}
	normalizedGUID, err := validateNonEmptyGUID(guid)
	if err != nil {
		return err
	}

	targetURL := c.buildURL(entity, normalizedGUID, action, nil)
	_, _, err = c.doWithRetry(ctx, http.MethodPost, targetURL, nil)
	return err
}

// List is a generic helper around Client.GetList that returns a typed slice.
func List[T any](ctx context.Context, client Client, entity string, query *QueryOptions) ([]T, error) {
	var items []T
	if err := client.GetList(ctx, entity, query, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// Get is a generic helper around Client.GetByGUID that returns a typed value.
func Get[T any](ctx context.Context, client Client, entity, guid string) (T, error) {
	var item T
	if err := client.GetByGUID(ctx, entity, guid, &item); err != nil {
		return item, err
	}
	return item, nil
}

// CreateEntity is a generic helper around Client.Create that returns the created typed entity.
func CreateEntity[T any](ctx context.Context, client Client, entity string, payload any) (T, error) {
	var created T
	if err := client.Create(ctx, entity, payload, &created); err != nil {
		return created, err
	}
	return created, nil
}

// UpdateEntity is a generic helper around Client.Update that returns the updated typed entity.
func UpdateEntity[T any](ctx context.Context, client Client, entity, guid string, payload any) (T, error) {
	var updated T
	if err := client.Update(ctx, entity, guid, payload, &updated); err != nil {
		return updated, err
	}
	return updated, nil
}

func (c *ODataClient) buildURL(entity, guid, action string, query *QueryOptions) string {
	u := *c.baseURL

	basePath := strings.TrimRight(u.Path, "/")
	baseEscaped := strings.TrimRight(u.EscapedPath(), "/")

	rawSeg := entity
	escapedSeg := url.PathEscape(entity)
	if guid != "" {
		suffix := fmt.Sprintf("(guid'%s')", guid)
		rawSeg += suffix
		escapedSeg += suffix
	}
	if action != "" {
		rawSeg += "/" + action
		escapedSeg += "/" + action
	}

	u.Path = basePath + "/" + rawSeg
	u.RawPath = baseEscaped + "/" + escapedSeg
	u.RawQuery = query.Encode()

	return u.String()
}

func (c *ODataClient) doWithRetry(ctx context.Context, method, targetURL string, body []byte) (int, []byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	sanitizedTarget := sanitizeURLForLog(targetURL)

	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}

		start := time.Now()
		status, respBody, retryAfter, err := c.doOnce(ctx, method, targetURL, body)
		elapsed := time.Since(start)

		if err == nil {
			if status >= 200 && status < 300 {
				c.logger.DebugContext(ctx, "odata request succeeded",
					slog.String("method", method),
					slog.String("url", sanitizedTarget),
					slog.Int("status", status),
					slog.Int("attempt", attempt+1),
					slog.Duration("duration", elapsed),
				)
				return status, respBody, nil
			}

			odataErr := parseODataError(status, respBody)
			if isRetryableStatus(status) && attempt < c.maxRetries {
				delay := c.retryDelay(attempt, retryAfter)
				c.logger.WarnContext(ctx, "odata request failed with retryable status",
					slog.String("method", method),
					slog.String("url", sanitizedTarget),
					slog.Int("status", status),
					slog.Int("attempt", attempt+1),
					slog.Duration("retry_in", delay),
					slog.Duration("duration", elapsed),
				)
				if sleepErr := sleepWithContext(ctx, delay); sleepErr != nil {
					return 0, nil, sleepErr
				}
				continue
			}

			c.logger.ErrorContext(ctx, "odata request failed",
				slog.String("method", method),
				slog.String("url", sanitizedTarget),
				slog.Int("status", status),
				slog.String("odata_code", odataErr.Code),
				slog.Duration("duration", elapsed),
			)
			return status, respBody, odataErr
		}

		if isContextError(ctx, err) || attempt >= c.maxRetries {
			c.logger.ErrorContext(ctx, "odata transport error",
				slog.String("method", method),
				slog.String("url", sanitizedTarget),
				slog.Int("attempt", attempt+1),
				slog.Duration("duration", elapsed),
				slog.String("error", err.Error()),
			)
			return 0, nil, err
		}

		delay := c.retryDelay(attempt, 0)
		c.logger.WarnContext(ctx, "odata transient network error, retrying",
			slog.String("method", method),
			slog.String("url", sanitizedTarget),
			slog.Int("attempt", attempt+1),
			slog.Duration("retry_in", delay),
			slog.Duration("duration", elapsed),
			slog.String("error", err.Error()),
		)
		if sleepErr := sleepWithContext(ctx, delay); sleepErr != nil {
			return 0, nil, sleepErr
		}
	}
}

func (c *ODataClient) doOnce(ctx context.Context, method, targetURL string, body []byte) (int, []byte, time.Duration, error) {
	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return 0, nil, 0, fmt.Errorf("odata: failed to build request: %w", err)
	}

	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgentValue)
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	if method == http.MethodPost || method == http.MethodPatch {
		req.Header.Set("Prefer", "return=representation")
	}
	if c.username != "" || c.password != "" {
		req.SetBasicAuth(c.username, c.password)
	}

	resp, err := c.httpClient.Do(req) //nolint:gosec // G704: BaseURL валидирован при создании клиента (http/https + host), entity и GUID валидированы
	if err != nil {
		return 0, nil, 0, err
	}
	defer resp.Body.Close() //nolint:errcheck,gosec // G104: bodyclose распознаёт только прямой вызов; тело прочитано, закрытие вторично

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return resp.StatusCode, nil, 0, fmt.Errorf("odata: failed to read response body: %w", err)
	}

	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
	return resp.StatusCode, respBody, retryAfter, nil
}

func (c *ODataClient) retryDelay(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		if retryAfter > c.maxBackoff {
			return c.maxBackoff
		}
		return retryAfter
	}

	delay := c.baseBackoff
	for i := 0; i < attempt; i++ {
		if delay >= c.maxBackoff/2 {
			return c.maxBackoff
		}
		delay *= 2
	}
	if delay > c.maxBackoff {
		return c.maxBackoff
	}
	return delay
}

func parseRetryAfter(val string) time.Duration {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" {
		return 0
	}
	if secs, err := strconv.Atoi(trimmed); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(trimmed); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func isRetryableStatus(status int) bool {
	return status == http.StatusTooManyRequests || (status >= 500 && status <= 599)
}

func isContextError(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func sanitizeURLForLog(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "<invalid-url>"
	}
	u.User = nil
	return u.String()
}

func unmarshalOptionalBody(status int, body []byte, dest any) error {
	if dest == nil || status == http.StatusNoContent || len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, dest); err != nil {
		return fmt.Errorf("odata: failed to decode response body: %w", err)
	}
	return nil
}

func validateEntityName(entity string) error {
	trimmed := strings.TrimSpace(entity)
	if trimmed == "" {
		return ErrEmptyEntity
	}
	if strings.ContainsAny(trimmed, "/\\?#") {
		return fmt.Errorf("%w: %q", ErrInvalidEntity, entity)
	}
	return nil
}

func validateDestination(dest any) error {
	if dest == nil {
		return ErrInvalidDestination
	}
	rv := reflect.ValueOf(dest)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return ErrInvalidDestination
	}
	return nil
}
