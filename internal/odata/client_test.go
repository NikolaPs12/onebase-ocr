package odata

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type testItem struct {
	RefKey       string `json:"Ref_Key"`
	Description  string `json:"Description"`
	DeletionMark bool   `json:"DeletionMark"`
}

func TestCyrillicURLAndBasicAuthAndNoSecretsInLogs(t *testing.T) {
	const (
		username = "1c_user"
		password = "SuperSecretPassword!123"
	)

	var (
		capturedRawPath   string
		capturedRawQuery  string
		capturedAuth      string
		capturedFilter    string
		capturedFormat    string
		capturedSelect    string
		capturedTop       string
		capturedSkip      string
		capturedOrderBy   string
		capturedExpand    string
		expectedBasicAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedRawPath = r.URL.EscapedPath()
		capturedRawQuery = r.URL.RawQuery
		capturedAuth = r.Header.Get("Authorization")
		q := r.URL.Query()
		capturedFormat = q.Get("$format")
		capturedFilter = q.Get("$filter")
		capturedSelect = q.Get("$select")
		capturedTop = q.Get("$top")
		capturedSkip = q.Get("$skip")
		capturedOrderBy = q.Get("$orderby")
		capturedExpand = q.Get("$expand")

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{
			"odata.metadata": "http://localhost/base/odata/standard.odata/$metadata#Catalog_Номенклатура",
			"value": [
				{"Ref_Key": "11111111-2222-3333-4444-555555555555", "Description": "Товар 1", "DeletionMark": false},
				{"Ref_Key": "66666666-7777-8888-9999-aaaaaaaaaaaa", "Description": "Товар 2", "DeletionMark": true}
			]
		}`))
	}))
	defer srv.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	client, err := NewClient(
		Config{
			BaseURL:  srv.URL + "/base/odata/standard.odata/",
			Username: username,
			Password: password,
		},
		WithLogger(logger),
		WithTimeout(5*time.Second),
		WithRetry(1),
	)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	query := NewQuery().
		WithFilter("Description eq 'Товар 1'").
		WithSelect("Ref_Key", "Description", "DeletionMark").
		WithTop(10).
		WithSkip(5).
		WithOrderBy("Description asc").
		WithExpand("ВидНоменклатуры")

	var items []testItem
	if err := client.GetList(context.Background(), "Catalog_Номенклатура", query, &items); err != nil {
		t.Fatalf("GetList failed: %v", err)
	}

	if !strings.Contains(capturedRawPath, "/base/odata/standard.odata/Catalog_%D0%9D%D0%BE%D0%BC%D0%B5%D0%BD%D0%BA%D0%BB%D0%B0%D1%82%D1%83%D1%80%D0%B0") {
		t.Fatalf("unexpected escaped path: %s", capturedRawPath)
	}
	if strings.Contains(capturedRawQuery, "+") {
		t.Fatalf("expected spaces to be encoded as %%20, got: %s", capturedRawQuery)
	}
	if capturedAuth != expectedBasicAuth {
		t.Fatalf("expected Authorization %q, got %q", expectedBasicAuth, capturedAuth)
	}
	if capturedFormat != "json" {
		t.Fatalf("expected $format=json, got %q", capturedFormat)
	}
	if capturedFilter != "Description eq 'Товар 1'" {
		t.Fatalf("unexpected $filter: %q", capturedFilter)
	}
	if capturedSelect != "Ref_Key,Description,DeletionMark" {
		t.Fatalf("unexpected $select: %q", capturedSelect)
	}
	if capturedTop != "10" || capturedSkip != "5" {
		t.Fatalf("unexpected $top/$skip: %q / %q", capturedTop, capturedSkip)
	}
	if capturedOrderBy != "Description asc" {
		t.Fatalf("unexpected $orderby: %q", capturedOrderBy)
	}
	if capturedExpand != "ВидНоменклатуры" {
		t.Fatalf("unexpected $expand: %q", capturedExpand)
	}

	if len(items) != 2 || items[0].Description != "Товар 1" || items[1].RefKey != "66666666-7777-8888-9999-aaaaaaaaaaaa" {
		t.Fatalf("unexpected decoded items: %+v", items)
	}

	logs := logBuf.String()
	if strings.Contains(logs, password) || strings.Contains(logs, expectedBasicAuth) || strings.Contains(logs, "Authorization") {
		t.Fatalf("sensitive credentials leaked into logs: %s", logs)
	}
}

func TestODataErrorParsing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{
			"odata.error": {
				"code": "-1",
				"message": {
					"lang": "ru",
					"value": "Ошибка проведения документа: недостаточно товара на складе"
				}
			}
		}`))
	}))
	defer srv.Close()

	client, err := NewClient(Config{BaseURL: srv.URL}, WithRetry(2))
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	var items []testItem
	err = client.GetList(context.Background(), "Document_ПоступлениеТоваровУслуг", nil, &items)
	if err == nil {
		t.Fatal("expected error, got nil")
	}

	var odataErr *ODataError
	if !errors.As(err, &odataErr) {
		t.Fatalf("expected *ODataError, got %T: %v", err, err)
	}
	if odataErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected status 400, got %d", odataErr.StatusCode)
	}
	if odataErr.Code != "-1" {
		t.Fatalf("expected code -1, got %q", odataErr.Code)
	}
	if odataErr.Lang != "ru" {
		t.Fatalf("expected lang ru, got %q", odataErr.Lang)
	}
	if odataErr.Message != "Ошибка проведения документа: недостаточно товара на складе" {
		t.Fatalf("unexpected message: %q", odataErr.Message)
	}
}

func TestCRUDAndDocumentPostingAndSoftDelete(t *testing.T) {
	const testGUID = "A1B2C3D4-E5F6-4789-ABCD-0123456789EF"
	const normalizedGUID = "a1b2c3d4-e5f6-4789-abcd-0123456789ef"

	var requests []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		requests = append(requests, r.Method+" "+r.URL.EscapedPath()+"?"+r.URL.RawQuery+" "+string(bodyBytes))
		w.Header().Set("Content-Type", "application/json")

		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Post()"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/Unpost()"):
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"Ref_Key":"` + normalizedGUID + `","Description":"Новый контрагент"}`))
		case r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"Ref_Key":"` + normalizedGUID + `","Description":"Новый контрагент"}`))
		case r.Method == http.MethodPatch:
			var patch map[string]any
			_ = json.Unmarshal(bodyBytes, &patch)
			if dm, ok := patch["DeletionMark"].(bool); ok && dm {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_, _ = w.Write([]byte(`{"Ref_Key":"` + normalizedGUID + `","Description":"Обновлённый контрагент"}`))
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer srv.Close()

	client, err := NewClient(Config{BaseURL: srv.URL + "/odata/standard.odata"})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx := context.Background()

	created, err := CreateEntity[testItem](ctx, client, "Catalog_Контрагенты", map[string]any{
		"Description": "Новый контрагент",
	})
	if err != nil {
		t.Fatalf("CreateEntity failed: %v", err)
	}
	if created.RefKey != normalizedGUID {
		t.Fatalf("expected RefKey %s, got %s", normalizedGUID, created.RefKey)
	}

	fetched, err := Get[testItem](ctx, client, "Catalog_Контрагенты", "{"+testGUID+"}")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if fetched.Description != "Новый контрагент" {
		t.Fatalf("unexpected Description: %q", fetched.Description)
	}

	updated, err := UpdateEntity[testItem](ctx, client, "Catalog_Контрагенты", testGUID, map[string]any{
		"Description": "Обновлённый контрагент",
	})
	if err != nil {
		t.Fatalf("UpdateEntity failed: %v", err)
	}
	if updated.Description != "Обновлённый контрагент" {
		t.Fatalf("unexpected updated Description: %q", updated.Description)
	}

	if err := client.PostDocument(ctx, "Document_ПоступлениеТоваровУслуг", testGUID); err != nil {
		t.Fatalf("PostDocument failed: %v", err)
	}
	if err := client.UnpostDocument(ctx, "Document_ПоступлениеТоваровУслуг", testGUID); err != nil {
		t.Fatalf("UnpostDocument failed: %v", err)
	}

	if err := client.Delete(ctx, "Catalog_Контрагенты", testGUID); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	softClient, err := NewClient(Config{BaseURL: srv.URL + "/odata/standard.odata"}, WithSoftDelete(true))
	if err != nil {
		t.Fatalf("NewClient softClient failed: %v", err)
	}
	if err := softClient.Delete(ctx, "Catalog_Контрагенты", testGUID); err != nil {
		t.Fatalf("Soft Delete failed: %v", err)
	}

	if len(requests) != 7 {
		t.Fatalf("expected 7 requests, got %d: %v", len(requests), requests)
	}
	if !strings.Contains(requests[3], "POST /odata/standard.odata/Document_%D0%9F%D0%BE%D1%81%D1%82%D1%83%D0%BF%D0%BB%D0%B5%D0%BD%D0%B8%D0%B5%D0%A2%D0%BE%D0%B2%D0%B0%D1%80%D0%BE%D0%B2%D0%A3%D1%81%D0%BB%D1%83%D0%B3(guid'"+normalizedGUID+"')/Post()") {
		t.Fatalf("unexpected PostDocument request: %s", requests[3])
	}
	if !strings.Contains(requests[4], "/Unpost()") {
		t.Fatalf("unexpected UnpostDocument request: %s", requests[4])
	}
	if !strings.HasPrefix(requests[5], "DELETE ") {
		t.Fatalf("expected DELETE request, got: %s", requests[5])
	}
	if !strings.HasPrefix(requests[6], "PATCH ") || !strings.Contains(requests[6], `"DeletionMark":true`) {
		t.Fatalf("expected soft delete PATCH DeletionMark=true, got: %s", requests[6])
	}
}

func TestRetryBackoffAndContextCancellation(t *testing.T) {
	var attempts atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n < 3 {
			status := http.StatusServiceUnavailable
			if n == 2 {
				status = http.StatusTooManyRequests
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"odata.error":{"code":"503","message":{"lang":"ru","value":"Сервер перегружен"}}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"value":[{"Ref_Key":"11111111-1111-1111-1111-111111111111","Description":"OK"}]}`))
	}))
	defer srv.Close()

	client, err := NewClient(
		Config{BaseURL: srv.URL},
		WithRetry(3),
		WithBackoff(10*time.Millisecond, 50*time.Millisecond),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	items, err := List[testItem](context.Background(), client, "Catalog_Контрагенты", nil)
	if err != nil {
		t.Fatalf("expected retry to succeed, got: %v", err)
	}
	if len(items) != 1 || attempts.Load() != 3 {
		t.Fatalf("expected 1 item after 3 attempts, got %d items / %d attempts", len(items), attempts.Load())
	}

	var cancelAttempts atomic.Int32
	cancelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancelAttempts.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer cancelSrv.Close()

	slowClient, err := NewClient(
		Config{BaseURL: cancelSrv.URL},
		WithRetry(5),
		WithBackoff(2*time.Second, 5*time.Second),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, err = List[testItem](ctx, slowClient, "Catalog_Контрагенты", nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if cancelAttempts.Load() != 1 {
		t.Fatalf("expected exactly 1 attempt before ctx cancel, got %d", cancelAttempts.Load())
	}
}

func TestGUIDAndFilterHelpersAndEnvConfig(t *testing.T) {
	if !IsEmptyGUID("") || !IsEmptyGUID(EmptyGUID) || !IsEmptyGUID("{"+EmptyGUID+"}") {
		t.Fatal("expected empty/zero GUIDs to be detected as empty")
	}
	if IsEmptyGUID("11111111-2222-3333-4444-555555555555") {
		t.Fatal("non-zero GUID reported as empty")
	}

	ts := time.Date(2026, 11, 25, 9, 30, 5, 0, time.UTC)
	if got := FormatDateTime(ts); got != "datetime'2026-11-25T09:30:05'" {
		t.Fatalf("unexpected FormatDateTime: %s", got)
	}
	if got := FormatGUID("A1B2C3D4-E5F6-4789-ABCD-0123456789EF"); got != "guid'a1b2c3d4-e5f6-4789-abcd-0123456789ef'" {
		t.Fatalf("unexpected FormatGUID: %s", got)
	}
	if got := EscapeStringLiteral("ООО 'Ромашка'"); got != "ООО ''Ромашка''" {
		t.Fatalf("unexpected EscapeStringLiteral: %s", got)
	}

	client, err := NewClient(Config{BaseURL: "http://localhost/odata"})
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	var dst testItem
	if err := client.GetByGUID(context.Background(), "Catalog_Контрагенты", EmptyGUID, &dst); !errors.Is(err, ErrEmptyGUID) {
		t.Fatalf("expected ErrEmptyGUID, got %v", err)
	}
	if err := client.GetByGUID(context.Background(), "Catalog_Контрагенты", "not-a-guid", &dst); !errors.Is(err, ErrInvalidGUID) {
		t.Fatalf("expected ErrInvalidGUID, got %v", err)
	}

	t.Setenv("ODATA_BASE_URL", "http://1c.local/base/odata/standard.odata/")
	t.Setenv("ODATA_USERNAME", "odata_user")
	t.Setenv("ODATA_PASSWORD", "secret")
	t.Setenv("ODATA_TIMEOUT", "45s")
	t.Setenv("ODATA_MAX_RETRIES", "5")
	t.Setenv("ODATA_SOFT_DELETE", "true")

	cfg, err := LoadConfigFromEnv()
	if err != nil {
		t.Fatalf("LoadConfigFromEnv failed: %v", err)
	}
	if cfg.Timeout != 45*time.Second || cfg.MaxRetries != 5 || !cfg.SoftDelete {
		t.Fatalf("unexpected env config: %+v", cfg)
	}
}
