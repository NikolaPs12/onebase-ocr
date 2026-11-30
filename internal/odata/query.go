package odata

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// EmptyGUID is the canonical zero UUID used by 1C:Enterprise for empty references.
const EmptyGUID = "00000000-0000-0000-0000-000000000000"

// QueryOptions defines OData system query parameters for collection requests.
// It can be populated directly as a struct literal or via fluent With* builder methods.
type QueryOptions struct {
	Filter  string
	Select  []string
	Top     int
	Skip    int
	OrderBy string
	Expand  []string
}

// NewQuery creates an empty QueryOptions builder.
func NewQuery() *QueryOptions {
	return &QueryOptions{}
}

// WithFilter sets the $filter expression.
func (q *QueryOptions) WithFilter(filter string) *QueryOptions {
	q.Filter = filter
	return q
}

// WithSelect sets the $select field list.
func (q *QueryOptions) WithSelect(fields ...string) *QueryOptions {
	q.Select = append([]string(nil), fields...)
	return q
}

// WithTop sets the $top limit (positive integer).
func (q *QueryOptions) WithTop(top int) *QueryOptions {
	q.Top = top
	return q
}

// WithSkip sets the $skip offset (positive integer).
func (q *QueryOptions) WithSkip(skip int) *QueryOptions {
	q.Skip = skip
	return q
}

// WithOrderBy sets the $orderby expression.
func (q *QueryOptions) WithOrderBy(orderBy string) *QueryOptions {
	q.OrderBy = orderBy
	return q
}

// WithExpand sets the $expand navigation property list.
func (q *QueryOptions) WithExpand(fields ...string) *QueryOptions {
	q.Expand = append([]string(nil), fields...)
	return q
}

// Values builds url.Values including mandatory $format=json.
func (q *QueryOptions) Values() url.Values {
	v := url.Values{}
	v.Set("$format", "json")

	if q == nil {
		return v
	}
	if filter := strings.TrimSpace(q.Filter); filter != "" {
		v.Set("$filter", filter)
	}
	if len(q.Select) > 0 {
		v.Set("$select", joinNonEmpty(q.Select))
	}
	if q.Top > 0 {
		v.Set("$top", strconv.Itoa(q.Top))
	}
	if q.Skip > 0 {
		v.Set("$skip", strconv.Itoa(q.Skip))
	}
	if orderBy := strings.TrimSpace(q.OrderBy); orderBy != "" {
		v.Set("$orderby", orderBy)
	}
	if len(q.Expand) > 0 {
		v.Set("$expand", joinNonEmpty(q.Expand))
	}

	return v
}

// Encode serializes query parameters for 1C OData, replacing '+' space encoding with '%20'
// for compatibility with strict 1C OData URI parsers.
func (q *QueryOptions) Encode() string {
	encoded := q.Values().Encode()
	return strings.ReplaceAll(encoded, "+", "%20")
}

func joinNonEmpty(items []string) string {
	filtered := make([]string, 0, len(items))
	for _, item := range items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			filtered = append(filtered, trimmed)
		}
	}
	return strings.Join(filtered, ",")
}

// IsEmptyGUID returns true if guid is blank or represents the 1C zero GUID.
func IsEmptyGUID(guid string) bool {
	cleaned := cleanGUID(guid)
	return cleaned == "" || cleaned == EmptyGUID
}

// NormalizeGUID validates and normalizes a UUID string into lowercase 8-4-4-4-12 form.
func NormalizeGUID(guid string) (string, error) {
	cleaned := cleanGUID(guid)
	if cleaned == "" {
		return "", ErrEmptyGUID
	}
	if !isValidUUIDFormat(cleaned) {
		return "", fmt.Errorf("%w: %q", ErrInvalidGUID, guid)
	}
	return cleaned, nil
}

func validateNonEmptyGUID(guid string) (string, error) {
	normalized, err := NormalizeGUID(guid)
	if err != nil {
		return "", err
	}
	if normalized == EmptyGUID {
		return "", ErrEmptyGUID
	}
	return normalized, nil
}

func cleanGUID(guid string) string {
	s := strings.TrimSpace(guid)
	s = strings.TrimPrefix(s, "{")
	s = strings.TrimSuffix(s, "}")
	return strings.ToLower(strings.TrimSpace(s))
}

func isValidUUIDFormat(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
	}
	return true
}

// FormatGUID formats a GUID for use in 1C OData $filter expressions: guid'xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx'.
// Empty input produces guid'00000000-0000-0000-0000-000000000000'.
func FormatGUID(guid string) string {
	cleaned := cleanGUID(guid)
	if cleaned == "" {
		cleaned = EmptyGUID
	}
	return fmt.Sprintf("guid'%s'", cleaned)
}

// FormatDateTime formats a time.Time for use in 1C OData $filter expressions: datetime'YYYY-MM-DDTHH:MM:SS'.
func FormatDateTime(t time.Time) string {
	return fmt.Sprintf("datetime'%s'", t.Format("2006-01-02T15:04:05"))
}

// EscapeStringLiteral escapes single quotes in a string literal for 1C OData $filter expressions.
func EscapeStringLiteral(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}
