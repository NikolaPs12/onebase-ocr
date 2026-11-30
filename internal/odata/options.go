package odata

import (
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	defaultTimeout     = 30 * time.Second
	defaultMaxRetries  = 3
	defaultBaseBackoff = 500 * time.Millisecond
	defaultMaxBackoff  = 10 * time.Second
)

// Config holds connection, authentication, retry, and logging settings for ODataClient.
type Config struct {
	BaseURL     string
	Username    string
	Password    string
	Timeout     time.Duration
	MaxRetries  int
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
	SoftDelete  bool
	Logger      *slog.Logger
	HTTPClient  *http.Client
	Transport   http.RoundTripper
}

// DefaultConfig returns a Config populated with sensible production defaults.
func DefaultConfig() Config {
	return Config{
		Timeout:     defaultTimeout,
		MaxRetries:  defaultMaxRetries,
		BaseBackoff: defaultBaseBackoff,
		MaxBackoff:  defaultMaxBackoff,
		Logger:      slog.Default(),
	}
}

// LoadConfigFromEnv reads OData client configuration from environment variables:
//   - ODATA_BASE_URL
//   - ODATA_USERNAME
//   - ODATA_PASSWORD
//   - ODATA_TIMEOUT (duration string like "30s" or integer seconds like "30")
//   - ODATA_MAX_RETRIES (non-negative integer)
//   - ODATA_SOFT_DELETE (boolean, e.g. "true" / "1")
func LoadConfigFromEnv() (Config, error) {
	cfg := DefaultConfig()
	cfg.BaseURL = strings.TrimSpace(os.Getenv("ODATA_BASE_URL"))
	cfg.Username = os.Getenv("ODATA_USERNAME")
	cfg.Password = os.Getenv("ODATA_PASSWORD")

	if rawTimeout := strings.TrimSpace(os.Getenv("ODATA_TIMEOUT")); rawTimeout != "" {
		d, err := parseDurationOrSeconds(rawTimeout)
		if err != nil {
			return Config{}, fmt.Errorf("%w: invalid ODATA_TIMEOUT %q: %v", ErrInvalidConfig, rawTimeout, err)
		}
		cfg.Timeout = d
	}

	if rawRetries := strings.TrimSpace(os.Getenv("ODATA_MAX_RETRIES")); rawRetries != "" {
		retries, err := strconv.Atoi(rawRetries)
		if err != nil || retries < 0 {
			return Config{}, fmt.Errorf("%w: invalid ODATA_MAX_RETRIES %q", ErrInvalidConfig, rawRetries)
		}
		cfg.MaxRetries = retries
	}

	if rawSoftDelete := strings.TrimSpace(os.Getenv("ODATA_SOFT_DELETE")); rawSoftDelete != "" {
		softDelete, err := strconv.ParseBool(rawSoftDelete)
		if err != nil {
			return Config{}, fmt.Errorf("%w: invalid ODATA_SOFT_DELETE %q: %v", ErrInvalidConfig, rawSoftDelete, err)
		}
		cfg.SoftDelete = softDelete
	}

	return cfg, nil
}

func parseDurationOrSeconds(raw string) (time.Duration, error) {
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0, fmt.Errorf("timeout must be positive")
		}
		return time.Duration(secs) * time.Second, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, fmt.Errorf("timeout must be positive")
	}
	return d, nil
}

// Option configures an ODataClient during construction.
type Option func(*Config)

// WithBaseURL sets the base OData endpoint URL.
func WithBaseURL(baseURL string) Option {
	return func(c *Config) {
		c.BaseURL = strings.TrimSpace(baseURL)
	}
}

// WithCredentials sets Basic Auth username and password.
func WithCredentials(username, password string) Option {
	return func(c *Config) {
		c.Username = username
		c.Password = password
	}
}

// WithTimeout sets the HTTP client request timeout.
func WithTimeout(timeout time.Duration) Option {
	return func(c *Config) {
		c.Timeout = timeout
	}
}

// WithRetry sets the maximum number of retry attempts on transient network errors, 429, and 5xx responses.
func WithRetry(maxRetries int) Option {
	return func(c *Config) {
		c.MaxRetries = maxRetries
	}
}

// WithBackoff sets the initial and maximum exponential backoff durations between retries.
func WithBackoff(base, max time.Duration) Option {
	return func(c *Config) {
		c.BaseBackoff = base
		c.MaxBackoff = max
	}
}

// WithLogger sets the structured slog.Logger used by the client.
func WithLogger(logger *slog.Logger) Option {
	return func(c *Config) {
		c.Logger = logger
	}
}

// WithHTTPClient provides a custom *http.Client for making requests.
func WithHTTPClient(httpClient *http.Client) Option {
	return func(c *Config) {
		c.HTTPClient = httpClient
	}
}

// WithTransport sets a custom http.RoundTripper (used when HTTPClient is not explicitly provided).
func WithTransport(rt http.RoundTripper) Option {
	return func(c *Config) {
		c.Transport = rt
	}
}

// WithSoftDelete configures Delete to set DeletionMark=true via PATCH instead of issuing HTTP DELETE.
func WithSoftDelete(enabled bool) Option {
	return func(c *Config) {
		c.SoftDelete = enabled
	}
}

func newDefaultTransport() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		MaxConnsPerHost:       50,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}
