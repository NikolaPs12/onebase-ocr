package ui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ivantit66/onebase/internal/auth"
	"github.com/ivantit66/onebase/internal/dococr"
	"github.com/ivantit66/onebase/internal/llm"
	"github.com/ivantit66/onebase/internal/metadata"
	"github.com/ivantit66/onebase/internal/runtime"
	"github.com/ivantit66/onebase/internal/storage"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func ocrTestUploadRequest(t *testing.T, url string, filename string, content []byte, extraFields map[string]string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range extraFields {
		require.NoError(t, mw.WriteField(k, v))
	}
	fw, err := mw.CreateFormFile("file", filename)
	require.NoError(t, err)
	_, err = fw.Write(content)
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	req := httptest.NewRequest(http.MethodPost, url, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestOCRSecurity_SSRF_CustomEndpoint_ErrorMasking_And_TokenCap(t *testing.T) {
	s, ctx := newSubmitTestServer(t, nil)
	s.tmpl = tmpl
	authDB, err := storage.ConnectSQLite(ctx, filepath.Join(t.TempDir(), "auth.db"))
	require.NoError(t, err)
	t.Cleanup(func() { authDB.Close() })
	repo := auth.NewRepo(authDB)
	require.NoError(t, repo.EnsureSchema(ctx))
	_, err = repo.Create(ctx, "admin", "password1", "Admin", true)
	require.NoError(t, err)
	s.authRepo = repo
	require.NoError(t, s.store.SaveAIDataScope(ctx, storage.AIDataScopeRBAC))
	require.NoError(t, s.store.EnsureAIAuditSchema(ctx))
	require.NoError(t, s.store.SaveAIDailyTokenCap(ctx, 100))

	nonAdmin := &auth.User{
		ID:      "u-user",
		Login:   "warehouse",
		IsAdmin: false,
		Roles: []*auth.Role{{
			Name:        "Кладовщик",
			Permissions: auth.Permission{AIDataAccess: true},
		}},
	}

	// 1. Не-администратор с metadata SSRF URL -> 403.
	reqSSRF := ocrTestUploadRequest(t, "/ui/ocr/recognize", "a.png", []byte{0x89, 'P', 'N', 'G', '\r', '\n'}, map[string]string{
		"ocr_base_url": "http://169.254.169.254/latest/meta-data",
	})
	reqSSRF = reqSSRF.WithContext(auth.ContextWithUser(reqSSRF.Context(), nonAdmin))
	rrSSRF := httptest.NewRecorder()
	s.ocrRecognize(rrSSRF, reqSSRF)
	require.Equal(t, http.StatusForbidden, rrSSRF.Code)

	// 2. Не-администратор с произвольным внешним endpoint / ключом -> 403.
	reqExt := ocrTestUploadRequest(t, "/ui/ocr/recognize", "a.png", []byte{0x89, 'P', 'N', 'G', '\r', '\n'}, map[string]string{
		"ocr_mode":     "api",
		"ocr_provider": "openai",
		"ocr_api_key":  "sk-secret",
	})
	reqExt = reqExt.WithContext(auth.ContextWithUser(reqExt.Context(), nonAdmin))
	rrExt := httptest.NewRecorder()
	s.ocrRecognize(rrExt, reqExt)
	require.Equal(t, http.StatusForbidden, rrExt.Code)

	// 3. Администратор с link-local metadata URL -> 400.
	admin := &auth.User{ID: "u-admin", Login: "admin", IsAdmin: true}
	reqAdminSSRF := ocrTestUploadRequest(t, "/ui/ocr/recognize", "a.png", []byte{0x89, 'P', 'N', 'G', '\r', '\n'}, map[string]string{
		"ocr_mode":     "api",
		"ocr_api_key":  "k",
		"ocr_base_url": "http://169.254.169.254/v1",
	})
	reqAdminSSRF = reqAdminSSRF.WithContext(auth.ContextWithUser(reqAdminSSRF.Context(), admin))
	rrAdminSSRF := httptest.NewRecorder()
	s.ocrRecognize(rrAdminSSRF, reqAdminSSRF)
	require.Equal(t, http.StatusBadRequest, rrAdminSSRF.Code)

	// 4. Проверка маскировки секретов/тела ответа провайдера в safeOCRError.
	masked := safeOCRError(&llm.APIError{StatusCode: 500, Provider: "openai", Body: "internal stack trace sk-live-secret"})
	require.NotContains(t, masked, "sk-live-secret")
	require.Contains(t, masked, "HTTP 500")

	// 5. Проверка списания daily_token_cap (OCR + AI classification) и блокировки при превышении.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		reply := `{"header":{"doc_type":"Акт","number":"1","date":"2026-06-01","seller":{"name":"ООО А","inn":"7707083893"},"totals":{"total_with_vat":"100"}},"items":[{"line_no":1,"name":"Услуга","quantity":"1","price":"100","vat_rate":"Без НДС","amount_without_vat":"100","vat_amount":"0","amount_with_vat":"100"}]}`
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]any{{"type": "text", "text": reply}},
			"usage":   map[string]any{"input_tokens": 60, "output_tokens": 50},
		})
	}))
	defer srv.Close()
	require.NoError(t, s.store.SaveLLMConfig(ctx, llm.Config{
		Enabled:   true,
		Endpoints: []llm.Endpoint{{Name: "ep", Kind: llm.KindAnthropic, BaseURL: srv.URL, APIKey: "k"}},
		Models:    []llm.Model{{Name: "m", Endpoint: "ep", Vision: true}},
		Profiles:  []llm.Profile{{Task: llm.TaskDocuments, Models: []string{"m"}}},
	}))

	req1 := ocrTestUploadRequest(t, "/ui/ocr/recognize", "inv.png", []byte{0x89, 'P', 'N', 'G', '\r', '\n'}, nil)
	req1 = req1.WithContext(auth.ContextWithUser(req1.Context(), admin))
	rr1 := httptest.NewRecorder()
	s.ocrRecognize(rr1, req1)
	require.Equal(t, http.StatusOK, rr1.Code)

	// Использовано 110 токенов >= лимита 100 -> второй запрос отклоняется.
	req2 := ocrTestUploadRequest(t, "/ui/ocr/recognize", "inv2.png", []byte{0x89, 'P', 'N', 'G', '\r', '\n'}, nil)
	req2 = req2.WithContext(auth.ContextWithUser(req2.Context(), admin))
	rr2 := httptest.NewRecorder()
	s.ocrRecognize(rr2, req2)
	require.Contains(t, rr2.Body.String(), "Суточный лимит токенов ИИ исчерпан")
}

func TestOCRDraft_CatalogOver250_Duplicate409_AmbiguousOrg_And_ReadOnlyRBAC(t *testing.T) {
	entities := ocrDraftTestEntities()
	for i := range entities {
		if entities[i].Name == "ПоступлениеТоваров" {
			entities[i].Fields = append(entities[i].Fields, metadata.Field{Name: "ВходящийНомер", Type: metadata.FieldTypeString})
		}
	}
	s, ctx := newSubmitTestServer(t, entities)
	s.reg.Load(runtime.LoadOptions{
		Entities: entities,
		Enums:    []*metadata.Enum{{Name: "ВидКонтрагента", Values: []string{"Поставщик", "Покупатель"}}},
	})

	// Создаём 2 организации -> без точного совпадения ИНН не должно выбираться случайно.
	org1 := uuid.New()
	org2 := uuid.New()
	orgEnt := s.reg.GetEntity("Организация")
	require.NoError(t, s.store.Upsert(ctx, "Организация", org1, map[string]any{"Наименование": "ООО Один", "ИНН": "7701000001"}, orgEnt))
	require.NoError(t, s.store.Upsert(ctx, "Организация", org2, map[string]any{"Наименование": "ООО Два", "ИНН": "7701000002"}, orgEnt))

	// Создаём 300 позиций Номенклатуры (проверка снятия лимита 250).
	nomEnt := s.reg.GetEntity("Номенклатура")
	var targetNomID uuid.UUID
	for i := 1; i <= 300; i++ {
		id := uuid.New()
		name := fmt.Sprintf("Позиция-%03d", i)
		if i == 285 {
			name = "Кабель «Эксклюзивный» 285"
			targetNomID = id
		}
		require.NoError(t, s.store.Upsert(ctx, "Номенклатура", id, map[string]any{"Наименование": name}, nomEnt))
	}

	cpID := uuid.New()
	require.NoError(t, s.store.Upsert(ctx, "Контрагент", cpID, map[string]any{"Наименование": "ООО Поставщик", "ИНН": "7707083893"}, s.reg.GetEntity("Контрагент")))

	doc := dococr.Document{
		Header: dococr.Header{
			DocType: dococr.DocTypeUPD,
			Number:  "УПД-555",
			Date:    "2026-06-15",
			Seller:  dococr.Counterparty{Name: "ООО Поставщик", INN: "7707083893"},
			Buyer:   dococr.Counterparty{Name: "Неизвестный покупатель", INN: "9999999999"},
			Totals:  dococr.Totals{TotalWithVAT: decimal.NewFromInt(1200)},
		},
		Items: []dococr.LineItem{{
			LineNo:        1,
			Name:          `Кабель "Эксклюзивный" 285`,
			Unit:          "шт.",
			Quantity:      decimal.NewFromInt(2),
			Price:         decimal.NewFromInt(600),
			AmountWithVAT: decimal.NewFromInt(1200),
		}},
	}
	raw, err := json.Marshal(map[string]any{"entity": "ПоступлениеТоваров", "document": doc})
	require.NoError(t, err)

	req1 := httptest.NewRequest(http.MethodPost, "/ui/ocr/draft", bytes.NewReader(raw))
	req1.Header.Set("Content-Type", "application/json")
	rr1 := httptest.NewRecorder()
	s.ocrCreateDraft(rr1, req1)
	require.Equal(t, http.StatusOK, rr1.Code)

	var resp1 map[string]any
	require.NoError(t, json.Unmarshal(rr1.Body.Bytes(), &resp1))
	require.Equal(t, true, resp1["ok"])
	// Неоднозначная организация должна выдать предупреждение и остаться незаполненной.
	require.NotEmpty(t, resp1["warnings"])

	savedID := uuid.MustParse(fmt.Sprint(resp1["id"]))
	docEnt := s.reg.GetEntity("ПоступлениеТоваров")
	saved, err := s.store.GetByID(ctx, "ПоступлениеТоваров", savedID, docEnt)
	require.NoError(t, err)
	orgStr := fmt.Sprint(saved["Организация"])
	require.True(t, orgStr == "" || orgStr == "<nil>" || orgStr == uuid.Nil.String(), "should not pick random org when >1 exist, got %q", orgStr)

	tpRows, err := s.store.GetTablePartRows(ctx, "ПоступлениеТоваров", "Товары", savedID, docEnt.TableParts[0])
	require.NoError(t, err)
	require.Len(t, tpRows, 1)
	require.Equal(t, targetNomID.String(), fmt.Sprint(tpRows[0]["Номенклатура"]), "must find item #285 beyond old 250 limit")

	// Повторное создание с тем же ВходящийНомер/Датой/Контрагентом -> 409 Conflict.
	reqDup := httptest.NewRequest(http.MethodPost, "/ui/ocr/draft", bytes.NewReader(raw))
	reqDup.Header.Set("Content-Type", "application/json")
	rrDup := httptest.NewRecorder()
	s.ocrCreateDraft(rrDup, reqDup)
	require.Equal(t, http.StatusConflict, rrDup.Code)
	require.Contains(t, rrDup.Body.String(), `"duplicate":true`)

	// Без прав записи в Контрагент: имя строкой НЕ записывается в UUID-поле Поставщик.
	limitedUser := &auth.User{
		ID:      "u-lim",
		Login:   "lim",
		IsAdmin: false,
		Roles: []*auth.Role{{
			Name: "Ограниченный",
			Permissions: auth.Permission{
				AIDataAccess: true,
				Catalogs: map[string][]string{
					"Контрагент":  {"read"},
					"Организация": {"read"},
				},
				Documents: map[string][]string{
					"ПоступлениеТоваров": {"read", "write"},
				},
			},
		}},
	}
	resCtx := auth.ContextWithUser(ctx, limitedUser)
	fields, _, warnings := s.prepareOCRDraftFieldsWithWarnings(resCtx, docEnt, &dococr.Document{
		Header: dococr.Header{
			DocType: dococr.DocTypeUPD,
			Number:  "УПД-NEW",
			Date:    "2026-06-20",
			Seller:  dococr.Counterparty{Name: "Новый Контрагент Без Прав", INN: "7736050003"},
		},
	})
	if v, ok := fields["Поставщик"]; ok {
		_, uerr := uuid.Parse(fmt.Sprint(v))
		require.NoError(t, uerr, "Поставщик reference field must never hold raw string name")
	}
	require.NotEmpty(t, warnings)
}

func TestOCRAsyncJobs_StartAndPoll(t *testing.T) {
	s, ctx := newSubmitTestServer(t, nil)
	s.cfg.DatabaseType = "sqlite"
	s.cfg.DatabaseLocation = filepath.Join(t.TempDir(), "jobs.db")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		reply := `{"header":{"doc_type":"Акт","number":"J-1","date":"2026-06-01","seller":{"name":"ООО Тест","inn":"7707083893"},"totals":{"total_with_vat":"500"}},"items":[{"line_no":1,"name":"Работа","quantity":"1","price":"500","vat_rate":"Без НДС","amount_without_vat":"500","vat_amount":"0","amount_with_vat":"500"}]}`
		_ = json.NewEncoder(w).Encode(map[string]any{"content": []map[string]any{{"type": "text", "text": reply}}})
	}))
	defer srv.Close()
	require.NoError(t, s.store.SaveLLMConfig(ctx, llm.Config{
		Enabled:   true,
		Endpoints: []llm.Endpoint{{Name: "ep", Kind: llm.KindAnthropic, BaseURL: srv.URL, APIKey: "k"}},
		Models:    []llm.Model{{Name: "m", Endpoint: "ep", Vision: true}},
		Profiles:  []llm.Profile{{Task: llm.TaskDocuments, Models: []string{"m"}}},
	}))

	reqStart := ocrTestUploadRequest(t, "/ui/ocr/jobs", "job.png", []byte{0x89, 'P', 'N', 'G', '\r', '\n'}, nil)
	rrStart := httptest.NewRecorder()
	s.ocrStartJob(rrStart, reqStart)
	require.Equal(t, http.StatusAccepted, rrStart.Code)

	var started struct {
		JobID string `json:"job_id"`
		Total int    `json:"total"`
	}
	require.NoError(t, json.Unmarshal(rrStart.Body.Bytes(), &started))
	require.NotEmpty(t, started.JobID)
	require.Equal(t, 1, started.Total)

	require.Eventually(t, func() bool {
		rrPoll := httptest.NewRecorder()
		s.ocrJobStatus(rrPoll, httptest.NewRequest(http.MethodGet, "/ui/ocr/jobs/"+started.JobID, nil))
		if rrPoll.Code != http.StatusOK {
			return false
		}
		var snap struct {
			Status string                `json:"status"`
			Result *ocrRecognizeResponse `json:"result"`
		}
		if json.Unmarshal(rrPoll.Body.Bytes(), &snap) != nil || snap.Status != "done" || snap.Result == nil {
			return false
		}
		return len(snap.Result.Documents) == 1 && snap.Result.Documents[0].Header.Number == "J-1" &&
			snap.Result.SavedJSONFile != "" && !strings.ContainsAny(snap.Result.SavedJSONFile, `/\`)
	}, 5*time.Second, 25*time.Millisecond)
}
