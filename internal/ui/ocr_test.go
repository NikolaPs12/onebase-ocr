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

	"github.com/google/uuid"
	"github.com/ivantit66/onebase/internal/dococr"
	"github.com/ivantit66/onebase/internal/llm"
	"github.com/ivantit66/onebase/internal/metadata"
	"github.com/ivantit66/onebase/internal/runtime"
	"github.com/ivantit66/onebase/internal/storage"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

func TestOCRTemplateRenders(t *testing.T) {
	var buf bytes.Buffer
	err := tmpl.ExecuteTemplate(&buf, "page-ocr", map[string]any{
		"Lang":             "ru",
		"IsAdmin":          false,
		"Cfg":              Config{},
		"Configured":       true,
		"CanCreateDraft":   false,
		"DocumentEntities": []string(nil),
	})
	require.NoError(t, err)
	require.Contains(t, buf.String(), "/ui/ocr/recognize")
	require.Contains(t, buf.String(), "/ui/ocr/export")
	require.Contains(t, buf.String(), `id="ob-ocr-json"`)
	require.Contains(t, buf.String(), "ocr_documents.json")
	require.Contains(t, buf.String(), `name="ocr_quality"`)
	require.Contains(t, buf.String(), "Быстрый")
	require.Contains(t, buf.String(), "Средний")
	require.Contains(t, buf.String(), "Долгий")
	require.Contains(t, buf.String(), "чем дольше режим, тем выше точность распознавания")
}

func TestOCRRecognizeAndExportExcel(t *testing.T) {
	s, ctx := newSubmitTestServer(t, nil)
	s.tmpl = tmpl
	s.cfg.DatabaseType = "sqlite"
	s.cfg.DatabaseLocation = filepath.Join(t.TempDir(), "ocr_test.db")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		reply := `{
			"header": {
				"doc_type": "СчетНаОплату",
				"number": "СЧ-99",
				"date": "2026-08-01",
				"currency": "RUB",
				"seller": {"name": "ООО Поставщик", "inn": "7707083893"},
				"buyer": {"name": "ООО Покупатель", "inn": "500100732259"},
				"totals": {"amount_without_vat": "1000.00", "vat_amount": "200.00", "total_with_vat": "1200.00"}
			},
			"items": [
				{
					"line_no": 1,
					"name": "Серверная стойка",
					"unit": "шт",
					"quantity": "1",
					"price": "1000.00",
					"vat_rate": "20%",
					"amount_without_vat": "1000.00",
					"vat_amount": "200.00",
					"amount_with_vat": "1200.00"
				}
			]
		}`
		_ = json.NewEncoder(w).Encode(map[string]any{
			"content": []map[string]any{{"type": "text", "text": reply}},
			"usage":   map[string]any{},
		})
	}))
	defer srv.Close()

	cfg := llm.Config{
		Enabled:   true,
		Endpoints: []llm.Endpoint{{Name: "ep", Kind: llm.KindAnthropic, BaseURL: srv.URL, APIKey: "k"}},
		Models:    []llm.Model{{Name: "m", Endpoint: "ep", Vision: true}},
		Profiles:  []llm.Profile{{Task: llm.TaskDocuments, Models: []string{"m"}}},
	}
	require.NoError(t, s.store.SaveLLMConfig(ctx, cfg))

	// 1. Multipart upload → /ui/ocr/recognize
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "invoice.png")
	require.NoError(t, err)
	_, err = fw.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n'})
	require.NoError(t, err)
	require.NoError(t, mw.Close())

	req := httptest.NewRequest(http.MethodPost, "/ui/ocr/recognize", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rr := httptest.NewRecorder()
	s.ocrRecognize(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	var batch ocrRecognizeResponse
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &batch))
	require.Empty(t, batch.Errors)
	require.Len(t, batch.Documents, 1)
	require.Equal(t, "СЧ-99", batch.Documents[0].Header.Number)
	require.Equal(t, dococr.StatusOK, batch.Documents[0].ValidationStatus)
	require.NotEmpty(t, batch.SavedJSONFile)
	require.NotEmpty(t, batch.SavedXLSXFile)
	require.False(t, strings.ContainsAny(batch.SavedJSONFile, `/\`))
	require.False(t, strings.ContainsAny(batch.SavedXLSXFile, `/\`))

	dlReq := httptest.NewRequest(http.MethodGet, "/ui/ocr/archive/"+batch.SavedJSONFile, nil)
	dlRR := httptest.NewRecorder()
	s.ocrDownloadArchive(dlRR, dlReq)
	require.Equal(t, http.StatusOK, dlRR.Code)
	require.Contains(t, dlRR.Body.String(), "СЧ-99")

	// 2. JSON BatchResult → /ui/ocr/export (.xlsx)
	expReq := httptest.NewRequest(http.MethodPost, "/ui/ocr/export", bytes.NewReader(rr.Body.Bytes()))
	expReq.Header.Set("Content-Type", "application/json")
	expRR := httptest.NewRecorder()
	s.ocrExportExcel(expRR, expReq)
	require.Equal(t, http.StatusOK, expRR.Code)
	require.Contains(t, expRR.Header().Get("Content-Type"), "spreadsheetml.sheet")

	f, err := excelize.OpenReader(bytes.NewReader(expRR.Body.Bytes()))
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	cell, err := f.GetCellValue("Позиции", "H2")
	require.NoError(t, err)
	require.Equal(t, "Серверная стойка", cell)
}

func TestOCRCreateDraft_ForbiddenWithoutAIDataPermission(t *testing.T) {
	s, baseReq := flaggedUserAndServer(t)
	req := httptest.NewRequest(http.MethodPost, "/ui/ocr/draft", strings.NewReader(`{"entity":"Поступление"}`))
	req = req.WithContext(baseReq.Context())
	rr := httptest.NewRecorder()
	s.ocrCreateDraft(rr, req)
	require.Equal(t, http.StatusForbidden, rr.Code)
}

func TestSubsysBar_HasDataProcessingLink(t *testing.T) {
	out := renderNavSubs(t, []*metadata.Subsystem{
		{Name: "Закупки", Title: "Закупки"},
	})
	require.Contains(t, out, `href="/ui/ocr"`)
	require.Contains(t, out, "Обработка данных")
}

func TestBuildOCRConfigFromRequest_LocalAndAPI(t *testing.T) {
	// 1. Оба этапа локально
	req := httptest.NewRequest(http.MethodPost, "/ui/ocr/recognize", strings.NewReader("ocr_mode=local&analysis_mode=local"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	require.NoError(t, req.ParseForm())
	cfg, custom, algo, err := buildOCRConfigFromRequest(req)
	require.NoError(t, err)
	require.True(t, custom)
	require.False(t, algo)
	require.Len(t, cfg.Endpoints, 2)
	require.Equal(t, llm.KindCompatible, cfg.Endpoints[0].Kind)
	require.Equal(t, "http://127.0.0.1:1234/v1", cfg.Endpoints[0].BaseURL)
	require.Equal(t, "paddleocr-vl-1.6", cfg.Profiles[0].Models[0])
	require.Equal(t, "qwen/qwen3-4b-2507", cfg.Profiles[1].Models[0])

	// 2. Через API без ключа -> ошибка
	reqMissingKey := httptest.NewRequest(http.MethodPost, "/ui/ocr/recognize", strings.NewReader("ocr_mode=api&analysis_mode=local"))
	reqMissingKey.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	require.NoError(t, reqMissingKey.ParseForm())
	_, _, _, err = buildOCRConfigFromRequest(reqMissingKey)
	require.Error(t, err)
	require.Contains(t, err.Error(), "API-ключ")

	// 3. Оба этапа через API с ключами
	form := "ocr_mode=api&ocr_provider=openai&ocr_api_key=sk-ocr-123&ocr_model=gpt-4o&analysis_mode=api&analysis_provider=gemini&analysis_api_key=gem-456&analysis_model=gemini-2.5-flash"
	reqAPI := httptest.NewRequest(http.MethodPost, "/ui/ocr/recognize", strings.NewReader(form))
	reqAPI.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	require.NoError(t, reqAPI.ParseForm())
	cfgAPI, custom, algo, err := buildOCRConfigFromRequest(reqAPI)
	require.NoError(t, err)
	require.True(t, custom)
	require.False(t, algo)
	require.Equal(t, llm.KindOpenAI, cfgAPI.Endpoints[0].Kind)
	require.Equal(t, "sk-ocr-123", cfgAPI.Endpoints[0].APIKey)
	require.Equal(t, llm.KindGemini, cfgAPI.Endpoints[1].Kind)
	require.Equal(t, "gem-456", cfgAPI.Endpoints[1].APIKey)

	// 4. Третий вариант: алгоритмический разбор на 2-м этапе (без 2-й нейросети)
	reqAlgo := httptest.NewRequest(http.MethodPost, "/ui/ocr/recognize", strings.NewReader("ocr_mode=local&analysis_mode=algo"))
	reqAlgo.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	require.NoError(t, reqAlgo.ParseForm())
	cfgAlgo, custom, algo, err := buildOCRConfigFromRequest(reqAlgo)
	require.NoError(t, err)
	require.True(t, custom)
	require.True(t, algo)
	require.Len(t, cfgAlgo.Endpoints, 1)
	require.Equal(t, "paddleocr-vl-1.6", cfgAlgo.Profiles[0].Models[0])
}

func TestSuggestDocumentEntityAlgo(t *testing.T) {
	entities := []string{
		"ВозвратОтПокупателя",
		"ЗаказПокупателя",
		"ЗаказПоставщику",
		"Инвентаризация",
		"ОприходованиеТоваров",
		"ПеремещениеТоваров",
		"ПоступлениеТоваров",
		"РеализацияТоваров",
		"СписаниеТоваров",
	}
	ourINNs := map[string]bool{"7707083893": true}

	// Входящий счёт на оплату -> ПоступлениеТоваров (не ВозвратОтПокупателя!)
	ent, _ := suggestDocumentEntityAlgo(&dococr.Document{
		Header: dococr.Header{
			DocType: dococr.DocTypeInvoice,
			Seller:  dococr.Counterparty{INN: "7717027908"},
			Buyer:   dococr.Counterparty{INN: "7707083893"},
		},
	}, entities, ourINNs)
	require.Equal(t, "ПоступлениеТоваров", ent)

	// Исходящая УПД (наша организация — продавец) -> РеализацияТоваров
	ent, _ = suggestDocumentEntityAlgo(&dococr.Document{
		Header: dococr.Header{
			DocType: dococr.DocTypeUPD,
			Seller:  dococr.Counterparty{INN: "7707083893"},
			Buyer:   dococr.Counterparty{INN: "500100732259"},
		},
	}, entities, ourINNs)
	require.Equal(t, "РеализацияТоваров", ent)

	// Возврат товаров -> ВозвратОтПокупателя
	ent, _ = suggestDocumentEntityAlgo(&dococr.Document{
		Header:  dococr.Header{DocType: dococr.DocTypeOther},
		Quality: dococr.QualityMeta{RawNotes: "Акт на возврат товара от покупателя № 5"},
	}, entities, ourINNs)
	require.Equal(t, "ВозвратОтПокупателя", ent)
}

func TestOCRTemplateRenders_ScenarioSelector(t *testing.T) {
	var buf bytes.Buffer
	err := tmpl.ExecuteTemplate(&buf, "page-ocr", map[string]any{
		"Lang":             "ru",
		"IsAdmin":          true,
		"Cfg":              Config{},
		"Configured":       true,
		"CanCreateDraft":   true,
		"DocumentEntities": []string{"ВозвратОтПокупателя", "ПоступлениеТоваров"},
	})
	require.NoError(t, err)
	html := buf.String()
	require.Contains(t, html, `name="entity_mode"`)
	require.Contains(t, html, `id="ob-ocr-auto-draft"`)
	require.Contains(t, html, `id="ob-ocr-manual-entity"`)
}

func ocrDraftTestEntities() []*metadata.Entity {
	return []*metadata.Entity{
		{
			Kind: metadata.KindCatalog,
			Name: "Организация",
			Fields: []metadata.Field{
				{Name: "Наименование", Type: metadata.FieldTypeString},
				{Name: "ИНН", Type: metadata.FieldTypeString},
			},
		},
		{
			Kind:      metadata.KindCatalog,
			Name:      "Контрагент",
			Numerator: &metadata.Numerator{Prefix: "К-", Length: 6, Unique: true},
			Fields: []metadata.Field{
				{Name: "Код", Type: metadata.FieldTypeString},
				{Name: "Наименование", Type: metadata.FieldTypeString},
				{Name: "ПолноеНаименование", Type: metadata.FieldTypeString},
				{Name: "Вид", Type: "enum:ВидКонтрагента", EnumName: "ВидКонтрагента"},
				{Name: "ИНН", Type: metadata.FieldTypeString},
			},
		},
		{
			Kind: metadata.KindCatalog,
			Name: "Склад",
			Fields: []metadata.Field{
				{Name: "Наименование", Type: metadata.FieldTypeString},
			},
		},
		{
			Kind: metadata.KindCatalog,
			Name: "ЕдиницаИзмерения",
			Fields: []metadata.Field{
				{Name: "Наименование", Type: metadata.FieldTypeString},
				{Name: "Сокращение", Type: metadata.FieldTypeString},
			},
		},
		{
			Kind: metadata.KindCatalog,
			Name: "СтавкаНДС",
			Fields: []metadata.Field{
				{Name: "Наименование", Type: metadata.FieldTypeString},
				{Name: "Процент", Type: metadata.FieldTypeNumber},
			},
		},
		{
			Kind: metadata.KindCatalog,
			Name: "Номенклатура",
			Fields: []metadata.Field{
				{Name: "Наименование", Type: metadata.FieldTypeString},
				{Name: "Артикул", Type: metadata.FieldTypeString},
				{Name: "ЕдиницаИзмерения", Type: "reference:ЕдиницаИзмерения", RefEntity: "ЕдиницаИзмерения"},
				{Name: "СтавкаНДС", Type: "reference:СтавкаНДС", RefEntity: "СтавкаНДС"},
				{Name: "Активный", Type: metadata.FieldTypeBool},
			},
		},
		{
			Kind:      metadata.KindDocument,
			Name:      "ПоступлениеТоваров",
			Numerator: &metadata.Numerator{Prefix: "ПТ-", Length: 6, Period: "year"},
			Fields: []metadata.Field{
				{Name: "Номер", Type: metadata.FieldTypeString},
				{Name: "Дата", Type: metadata.FieldTypeDate},
				{Name: "Организация", Type: "reference:Организация", RefEntity: "Организация"},
				{Name: "Поставщик", Type: "reference:Контрагент", RefEntity: "Контрагент"},
				{Name: "Склад", Type: "reference:Склад", RefEntity: "Склад"},
				{Name: "Сумма", Type: metadata.FieldTypeNumber},
				{Name: "СуммаНДС", Type: metadata.FieldTypeNumber},
				{Name: "Комментарий", Type: metadata.FieldTypeString},
			},
			TableParts: []metadata.TablePart{
				{
					Name: "Товары",
					Fields: []metadata.Field{
						{Name: "Номенклатура", Type: "reference:Номенклатура", RefEntity: "Номенклатура"},
						{Name: "ЕдиницаИзмерения", Type: "reference:ЕдиницаИзмерения", RefEntity: "ЕдиницаИзмерения"},
						{Name: "Количество", Type: metadata.FieldTypeNumber},
						{Name: "Цена", Type: metadata.FieldTypeNumber},
						{Name: "Сумма", Type: metadata.FieldTypeNumber},
						{Name: "СтавкаНДС", Type: "reference:СтавкаНДС", RefEntity: "СтавкаНДС"},
						{Name: "СуммаНДС", Type: metadata.FieldTypeNumber},
					},
				},
			},
		},
		{
			Kind:      metadata.KindDocument,
			Name:      "РеализацияТоваров",
			Numerator: &metadata.Numerator{Prefix: "РТ-", Length: 6, Period: "year"},
			Fields: []metadata.Field{
				{Name: "Номер", Type: metadata.FieldTypeString},
				{Name: "Дата", Type: metadata.FieldTypeDate},
				{Name: "Организация", Type: "reference:Организация", RefEntity: "Организация"},
				{Name: "Покупатель", Type: "reference:Контрагент", RefEntity: "Контрагент"},
				{Name: "Склад", Type: "reference:Склад", RefEntity: "Склад"},
				{Name: "Сумма", Type: metadata.FieldTypeNumber},
				{Name: "Комментарий", Type: metadata.FieldTypeString},
			},
		},
	}
}

func TestOCRCreateDraft_TORG12_ResolvesOrgAndCreatesCatalogs(t *testing.T) {
	entities := ocrDraftTestEntities()
	s, ctx := newSubmitTestServer(t, entities)
	s.reg.Load(runtime.LoadOptions{
		Entities: entities,
		Enums: []*metadata.Enum{{
			Name:   "ВидКонтрагента",
			Values: []string{"Поставщик", "Покупатель"},
		}},
	})

	orgID := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	require.NoError(t, s.store.Upsert(ctx, "Организация", orgID, map[string]any{
		"Наименование": "ООО «Строй-Катастрофа»",
		"ИНН":          "7712345678",
	}, s.reg.GetEntity("Организация")))
	whID := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	require.NoError(t, s.store.Upsert(ctx, "Склад", whID, map[string]any{
		"Наименование": "Главный склад",
	}, s.reg.GetEntity("Склад")))

	payload := map[string]any{
		"entity": "ПоступлениеТоваров",
		"document": dococr.Document{
			Header: dococr.Header{
				DocType: dococr.DocTypeTORG12,
				Number:  "125",
				Date:    "2026-11-27",
				Seller:  dococr.Counterparty{Name: `ООО "Компания"`, INN: "7700000001"},
				Buyer:   dococr.Counterparty{Name: `ООО "Покупатель"`, INN: "7700000002"},
				Totals: dococr.Totals{
					AmountWithoutVAT: decimal.NewFromInt(1000),
					VATAmount:        decimal.NewFromInt(200),
					TotalWithVAT:     decimal.NewFromInt(1200),
				},
			},
			Items: []dococr.LineItem{
				{
					LineNo:           1,
					Name:             "Кабель ВВГ",
					Unit:             "шт.",
					Quantity:         decimal.NewFromInt(2),
					Price:            decimal.NewFromInt(500),
					VATRate:          "20%",
					AmountWithoutVAT: decimal.NewFromInt(1000),
					VATAmount:        decimal.NewFromInt(200),
					AmountWithVAT:    decimal.NewFromInt(1200),
				},
			},
		},
	}
	rawBody, err := json.Marshal(payload)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/ui/ocr/draft", bytes.NewReader(rawBody))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	s.ocrCreateDraft(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	var resp map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &resp))
	require.Empty(t, resp["error"])
	require.Equal(t, true, resp["ok"])

	docIDStr, ok := resp["id"].(string)
	require.True(t, ok)
	docID := uuid.MustParse(docIDStr)
	docEntity := s.reg.GetEntity("ПоступлениеТоваров")
	saved, err := s.store.GetByID(ctx, "ПоступлениеТоваров", docID, docEntity)
	require.NoError(t, err)
	require.Equal(t, orgID.String(), fmt.Sprint(saved["Организация"]))
	require.Equal(t, whID.String(), fmt.Sprint(saved["Склад"]))
	require.Equal(t, "ПТ-000001", saved["Номер"])
	require.NotEmpty(t, saved["Поставщик"])

	cpEntity := s.reg.GetEntity("Контрагент")
	cpID := uuid.MustParse(fmt.Sprint(saved["Поставщик"]))
	cpRow, err := s.store.GetByID(ctx, "Контрагент", cpID, cpEntity)
	require.NoError(t, err)
	require.Equal(t, `ООО "Компания"`, cpRow["Наименование"])
	require.Equal(t, "7700000001", cpRow["ИНН"])
	require.Equal(t, "Поставщик", cpRow["Вид"])

	tpRows, err := s.store.GetTablePartRows(ctx, "ПоступлениеТоваров", "Товары", docID, docEntity.TableParts[0])
	require.NoError(t, err)
	require.Len(t, tpRows, 1)
	require.NotEmpty(t, tpRows[0]["Номенклатура"])
	require.NotEmpty(t, tpRows[0]["ЕдиницаИзмерения"])
	require.NotEmpty(t, tpRows[0]["СтавкаНДС"])

	// Повторное создание черновика с другим типом кавычек не должно плодить дубль Контрагента.
	outPayload := map[string]any{
		"entity": "РеализацияТоваров",
		"document": dococr.Document{
			Header: dococr.Header{
				DocType: dococr.DocTypeUPD,
				Number:  "88",
				Date:    "27.11.2026",
				Seller:  dococr.Counterparty{Name: `ООО "Строй-Катастрофа"`, INN: "7712345678"},
				Buyer:   dococr.Counterparty{Name: `ООО «Компания»`},
				Totals:  dococr.Totals{TotalWithVAT: decimal.NewFromInt(500)},
			},
		},
	}
	rawOut, err := json.Marshal(outPayload)
	require.NoError(t, err)
	reqOut := httptest.NewRequest(http.MethodPost, "/ui/ocr/draft", bytes.NewReader(rawOut))
	reqOut.Header.Set("Content-Type", "application/json")
	rrOut := httptest.NewRecorder()
	s.ocrCreateDraft(rrOut, reqOut)
	require.Equal(t, http.StatusOK, rrOut.Code)

	var respOut map[string]any
	require.NoError(t, json.Unmarshal(rrOut.Body.Bytes(), &respOut))
	require.Empty(t, respOut["error"])
	require.Equal(t, true, respOut["ok"])

	outID := uuid.MustParse(respOut["id"].(string))
	outSaved, err := s.store.GetByID(ctx, "РеализацияТоваров", outID, s.reg.GetEntity("РеализацияТоваров"))
	require.NoError(t, err)
	require.Equal(t, orgID.String(), fmt.Sprint(outSaved["Организация"]))
	require.Equal(t, cpID.String(), fmt.Sprint(outSaved["Покупатель"]))

	cps, err := s.store.List(ctx, "Контрагент", cpEntity, storage.ListParams{RowFilterEvaluated: true})
	require.NoError(t, err)
	require.Len(t, cps, 1)
}
