package dococr

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-pdf/fpdf"
	"github.com/ivantit66/onebase/internal/llm"
	"github.com/ivantit66/onebase/internal/pdfimport"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

type mockLLM struct {
	fn func(ctx context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error)
}

func (m *mockLLM) Run(ctx context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error) {
	return m.fn(ctx, task, req)
}

func makeTestPDF(t *testing.T, pages []string) []byte {
	t.Helper()
	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.SetFont("Helvetica", "", 12)
	for _, txt := range pages {
		pdf.AddPage()
		if txt != "" {
			pdf.MultiCell(180, 6, txt, "", "L", false)
		}
	}
	var buf bytes.Buffer
	require.NoError(t, pdf.Output(&buf))
	return buf.Bytes()
}

func TestRecognizeBytes_ValidJSON(t *testing.T) {
	var gotReq llm.ChatRequest
	var gotTask string
	mock := &mockLLM{
		fn: func(_ context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error) {
			gotTask = task
			gotReq = req
			return llm.ChatResponse{
				Model: "gemini-2.5-flash",
				Text: `{
					"header": {
						"doc_type": "УПД",
						"number": "УПД-42",
						"date": "2026-05-15",
						"currency": "RUB",
						"seller": {"name": "ООО Ромашка", "inn": "7707083893", "kpp": "773601001", "ogrn": "1027700132195", "bik": "044525225"},
						"buyer": {"name": "ИП Иванов И.И.", "inn": "500100732259"},
						"contract": "Договор № 1",
						"totals": {"amount_without_vat": "1000.00", "vat_amount": "200.00", "total_with_vat": "1200.00"}
					},
					"items": [
						{
							"line_no": 1,
							"name": "Бумага А4",
							"article": "A4-500",
							"unit": "пач",
							"quantity": "2",
							"price": "500.00",
							"vat_rate": "20%",
							"amount_without_vat": "1000.00",
							"vat_amount": "200.00",
							"amount_with_vat": "1200.00",
							"confidence": 0.99
						}
					],
					"quality": {"confidence": 0.98}
				}`,
			}, nil
		},
	}

	rec := NewRecognizer(mock, Options{})
	doc, err := rec.RecognizeBytes(context.Background(), "upd.png", []byte{0x89, 'P', 'N', 'G'})
	require.NoError(t, err)
	require.Equal(t, llm.TaskDocuments, gotTask)
	require.True(t, gotReq.JSON)
	require.True(t, gotReq.HasImages())
	require.Equal(t, ModeVision, doc.Quality.Mode)
	require.Equal(t, "gemini-2.5-flash", doc.Quality.Model)
	require.Equal(t, DocTypeUPD, doc.Header.DocType)
	require.Equal(t, "УПД-42", doc.Header.Number)
	require.Equal(t, "2026-05-15", doc.Header.Date)
	require.Equal(t, "7707083893", doc.Header.Seller.INN)
	require.Equal(t, StatusOK, doc.ValidationStatus)
	require.Empty(t, doc.Warnings)
	require.True(t, doc.Header.Totals.TotalWithVAT.Equal(decimal.RequireFromString("1200.00")))
}

func TestParseLLMResponse_MarkdownAndCommaNumbers(t *testing.T) {
	raw := "Вот распознанный документ:\n```json\n" + `{
		"header": {
			"doc_type": "Товарная накладная ТОРГ-12",
			"number": "  105/А ",
			"date": "19.11.2026",
			"currency": "руб.",
			"seller": {"name": "ООО Поставщик", "inn": "7707083893"},
			"buyer": {"name": "ООО Покупатель", "inn": "7736050003"},
			"totals": {"amount_without_vat": "1 234,50", "vat_amount": "246,90", "total_with_vat": "1 481,40"}
		},
		"items": [
			{
				"name": "Кабель ВВГ",
				"unit": "м",
				"quantity": "10",
				"price": "123,45",
				"vat_rate": "20%",
				"amount_without_vat": "1 234,50",
				"vat_amount": "246,90",
				"amount_with_vat": "1 481,40"
			}
		]
	}` + "\n```\nГотово!"

	doc, err := ParseLLMResponse(raw)
	require.NoError(t, err)
	require.Equal(t, DocTypeTORG12, doc.Header.DocType)
	require.Equal(t, "105/А", doc.Header.Number)
	require.Equal(t, "2026-11-19", doc.Header.Date)
	require.Equal(t, "RUB", doc.Header.Currency)
	require.True(t, doc.Header.Totals.TotalWithVAT.Equal(decimal.RequireFromString("1481.40")))

	// Invalid JSON fails cleanly
	_, err = ParseLLMResponse("это просто текст без json")
	require.Error(t, err)
}

func TestValidate_ArithmeticAndRequisites(t *testing.T) {
	doc := &Document{
		Header: Header{
			DocType: DocTypeAct,
			Number:  "ACT-1",
			Date:    "2026-99-01", // invalid date
			Seller: Counterparty{
				Name: "ООО Тест",
				INN:  "7707083890", // invalid checksum (correct is 7707083893)
				KPP:  "BAD",
				BIK:  "12345",
			},
			Totals: Totals{
				AmountWithoutVAT: decimal.RequireFromString("1000.00"),
				VATAmount:        decimal.RequireFromString("200.00"),
				TotalWithVAT:     decimal.RequireFromString("1500.00"), // mismatch!
			},
		},
		Items: []LineItem{
			{
				LineNo:           1,
				Name:             "Услуга монтажа",
				Quantity:         decimal.RequireFromString("2"),
				Price:            decimal.RequireFromString("400.00"),
				VATRate:          "20%",
				AmountWithoutVAT: decimal.RequireFromString("900.00"),  // 2*400=800 != 900
				VATAmount:        decimal.RequireFromString("180.00"),
				AmountWithVAT:    decimal.RequireFromString("1100.00"), // 900+180=1080 != 1100
			},
		},
	}

	Validate(doc)
	require.Equal(t, StatusErrors, doc.ValidationStatus)

	codes := make(map[string]bool)
	for _, w := range doc.Warnings {
		codes[w.Code] = true
	}
	require.True(t, codes["INVALID_DATE"])
	require.True(t, codes["INVALID_INN"])
	require.True(t, codes["INVALID_KPP"])
	require.True(t, codes["INVALID_BIK"])
	require.True(t, codes["LINE_AMOUNT_MISMATCH"])
	require.True(t, codes["LINE_TOTAL_MISMATCH"])
	require.True(t, codes["HEADER_TOTAL_MISMATCH"])
	require.True(t, codes["ITEMS_SUM_TOTAL_MISMATCH"])
	require.NotEmpty(t, doc.Items[0].Warnings)
}

func TestValidateINN(t *testing.T) {
	require.NoError(t, ValidateINN("7707083893"))   // 10 digits valid (Сбербанк)
	require.NoError(t, ValidateINN("500100732259")) // 12 digits valid
	require.Error(t, ValidateINN("7707083890"))     // bad 10-digit checksum
	require.Error(t, ValidateINN("500100732250"))   // bad 12-digit checksum
	require.Error(t, ValidateINN("12345"))          // wrong length
}

func TestRecognizeBytes_PDFVectorAndScanMultiPage(t *testing.T) {
	vectorPDF := makeTestPDF(t, []string{
		"Invoice N 123 Date 10.05.2026 Seller OOO Vector Amount 1200.00",
		"Page 2 Item 2 Delivery 200.00 Total 1400.00",
	})
	scanPDF := makeTestPDF(t, []string{"", ""}) // 2 pages with no text layer

	var seenRequests []llm.ChatRequest
	mock := &mockLLM{
		fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
			seenRequests = append(seenRequests, req)
			return llm.ChatResponse{
				Model: "test-model",
				Text: `{
					"header": {
						"doc_type": "СчетНаОплату",
						"number": "123",
						"date": "2026-05-10",
						"seller": {"name": "ООО Вектор", "inn": "7707083893"},
						"totals": {"amount_without_vat": "1400.00", "vat_amount": "0", "total_with_vat": "1400.00"}
					},
					"items": [
						{"line_no": 1, "name": "Товар 1", "quantity": "1", "price": "1200.00", "vat_rate": "Без НДС", "amount_without_vat": "1200.00", "vat_amount": "0", "amount_with_vat": "1200.00"},
						{"line_no": 2, "name": "Доставка", "quantity": "1", "price": "200.00", "vat_rate": "Без НДС", "amount_without_vat": "200.00", "vat_amount": "0", "amount_with_vat": "200.00"}
					]
				}`,
			}, nil
		},
	}

	rec := NewRecognizer(mock, Options{})

	// 1. Векторный PDF → текстовый режим без отправки бинарного PDF.
	docVec, err := rec.RecognizeBytes(context.Background(), "vector.pdf", vectorPDF)
	require.NoError(t, err)
	require.Equal(t, ModePDFText, docVec.Quality.Mode)
	require.Equal(t, 2, docVec.Quality.PageCount)
	require.Len(t, docVec.Items, 2)
	require.False(t, seenRequests[0].HasImages())
	require.Contains(t, seenRequests[0].Messages[0].Parts[0].Text, "Страница 2")

	// 2. Скан-PDF (без текстового слоя) → Vision с application/pdf.
	docScan, err := rec.RecognizeBytes(context.Background(), "scan.pdf", scanPDF)
	require.NoError(t, err)
	require.Equal(t, ModeVision, docScan.Quality.Mode)
	require.Equal(t, 2, docScan.Quality.PageCount)
	require.True(t, seenRequests[1].HasImages())
	require.Equal(t, "application/pdf", seenRequests[1].Messages[0].Parts[1].MimeType)
}

func TestExportExcel_WorkbookStructureFormulasAndTypes(t *testing.T) {
	doc1 := &Document{
		Header: Header{
			DocType:  DocTypeUPD,
			Number:   "001",
			Date:     "2026-05-15",
			Currency: "RUB",
			Seller:   Counterparty{Name: "ООО Альфа", INN: "7707083893", BIK: "044525225"},
			Buyer:    Counterparty{Name: "ООО Бета", INN: "500100732259"},
			Totals: Totals{
				AmountWithoutVAT: decimal.RequireFromString("1000.00"),
				VATAmount:        decimal.RequireFromString("200.00"),
				TotalWithVAT:     decimal.RequireFromString("1200.00"),
			},
		},
		Items: []LineItem{
			{
				LineNo:           1,
				Name:             "Монитор",
				Unit:             "шт",
				Quantity:         decimal.RequireFromString("1"),
				Price:            decimal.RequireFromString("1000.00"),
				VATRate:          "20%",
				AmountWithoutVAT: decimal.RequireFromString("1000.00"),
				VATAmount:        decimal.RequireFromString("200.00"),
				AmountWithVAT:    decimal.RequireFromString("1200.00"),
			},
		},
		Quality: QualityMeta{SourceFile: "doc1.png", PageCount: 1, Mode: ModeVision},
	}
	Validate(doc1)

	doc2 := &Document{
		Header: Header{
			DocType: DocTypeAct,
			Number:  "002",
			Date:    "2026-05-16",
			Seller:  Counterparty{Name: "ООО Гамма", INN: "1111111111"}, // invalid INN
			Totals: Totals{
				AmountWithoutVAT: decimal.RequireFromString("500.00"),
				VATAmount:        decimal.Zero,
				TotalWithVAT:     decimal.RequireFromString("600.00"), // mismatch!
			},
		},
		Quality: QualityMeta{SourceFile: "doc2.pdf", PageCount: 2, Mode: ModePDFText},
	}
	Validate(doc2)

	xlsxData, err := ExportExcel(&BatchResult{
		Documents: []*Document{doc1, doc2},
		Errors:    []FileError{{File: "broken.png", Error: "не удалось прочитать"}},
	})
	require.NoError(t, err)
	require.NotEmpty(t, xlsxData)

	f, err := excelize.OpenReader(bytes.NewReader(xlsxData))
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	require.Equal(t, []string{sheetRegistry, sheetHeaders, sheetItems, sheetWarnings}, f.GetSheetList())

	// Проверяем формулу итогов на листе «Реестр документов».
	formula, err := f.GetCellFormula(sheetRegistry, "O4")
	require.NoError(t, err)
	require.Equal(t, "SUM(O2:O3)", formula)

	// Проверяем числовой тип ячейки суммы (excelize возвращает CellTypeNumber или CellTypeUnset).
	ct, err := f.GetCellType(sheetRegistry, "O2")
	require.NoError(t, err)
	require.Contains(t, []excelize.CellType{excelize.CellTypeNumber, excelize.CellTypeUnset}, ct)
	val, err := f.GetCellValue(sheetRegistry, "O2", excelize.Options{RawCellValue: true})
	require.NoError(t, err)
	require.Equal(t, "1200", val)

	// Проверяем формат даты на ячейке G2 (не строка, а Excel-дата с форматом dd.mm.yyyy).
	dateStyleID, err := f.GetCellStyle(sheetRegistry, "G2")
	require.NoError(t, err)
	dateStyle, err := f.GetStyle(dateStyleID)
	require.NoError(t, err)
	require.NotNil(t, dateStyle.CustomNumFmt)
	require.Equal(t, "dd.mm.yyyy", *dateStyle.CustomNumFmt)

	// Проверяем сохранение лидирующего нуля БИК на листе «Реквизиты и шапка».
	bikVal, err := f.GetCellValue(sheetHeaders, "L2")
	require.NoError(t, err)
	require.Equal(t, "044525225", bikVal)

	// Проверяем формулу итогов на листе «Позиции».
	itemsFormula, err := f.GetCellFormula(sheetItems, "P3")
	require.NoError(t, err)
	require.Equal(t, "SUM(P2:P2)", itemsFormula)

	// Проверяем лист «Ошибки и сверка» (содержит ошибку файла и ошибки doc2).
	warnFile, err := f.GetCellValue(sheetWarnings, "A2")
	require.NoError(t, err)
	require.Equal(t, "broken.png", warnFile)

	// Проверяем, что ячейка с неверным ИНН на листе «Реестр документов» подсвечена красной заливкой.
	styleID, err := f.GetCellStyle(sheetRegistry, "I3")
	require.NoError(t, err)
	st, err := f.GetStyle(styleID)
	require.NoError(t, err)
	require.Contains(t, st.Fill.Color, "FDE8E8")
}

func TestCollectFilesAndRecognizeBatch(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "a.png"), []byte("png"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b.jpg"), []byte("jpg"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "note.txt"), []byte("ignore"), 0o600))

	files, err := CollectFiles(dir, false)
	require.NoError(t, err)
	require.Len(t, files, 2)

	mock := &mockLLM{
		fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
			txt := req.Messages[0].Parts[0].Text
			if strings.Contains(txt, "b.jpg") {
				return llm.ChatResponse{Text: "not json"}, nil
			}
			return llm.ChatResponse{
				Text: `{"header":{"doc_type":"Чек","number":"1","date":"2026-05-01","seller":{"name":"Магазин"},"totals":{"total_with_vat":"100.00"}}}`,
			}, nil
		},
	}

	rec := NewRecognizer(mock, Options{})
	res, err := rec.RecognizeBatch(context.Background(), files, BatchOptions{Concurrency: 2})
	require.NoError(t, err)
	require.Len(t, res.Documents, 1)
	require.Len(t, res.Errors, 1)
	require.Contains(t, res.Errors[0].File, "b.jpg")
}

func TestValidate_RealWorldSampleLayouts(t *testing.T) {
	// 1. УПД статус 2 без НДС (по образцу upd.png: ООО Альфа / ООО Бета, 3 позиции, 18400.00).
	upd := &Document{
		Header: Header{
			DocType:  DocTypeUPD,
			Number:   "255",
			Date:     "2023-07-20",
			Currency: "RUB",
			Seller:   Counterparty{Name: `ООО "Альфа"`, INN: "7727098760", KPP: "772701001"},
			Buyer:    Counterparty{Name: `ООО "Бета"`, INN: "7716502558", KPP: "771601001"},
			Contract: "Договор поставки от 03.07.2023 N 232",
			Totals: Totals{
				AmountWithoutVAT: decimal.RequireFromString("18400.00"),
				VATAmount:        decimal.Zero,
				TotalWithVAT:     decimal.RequireFromString("18400.00"),
			},
		},
		Items: []LineItem{
			{LineNo: 1, Article: "00129", Name: "Гвозди 200", Unit: "кг", Quantity: decimal.RequireFromString("50"), Price: decimal.RequireFromString("200.00"), AmountWithoutVAT: decimal.RequireFromString("10000.00"), AmountWithVAT: decimal.RequireFromString("10000.00")},
			{LineNo: 2, Article: "00356", Name: "Гвозди 150", Unit: "кг", Quantity: decimal.RequireFromString("20"), Price: decimal.RequireFromString("150.00"), AmountWithoutVAT: decimal.RequireFromString("3000.00"), AmountWithVAT: decimal.RequireFromString("3000.00")},
			{LineNo: 3, Article: "01022", Name: "Саморезы 50", Unit: "кг", Quantity: decimal.RequireFromString("30"), Price: decimal.RequireFromString("180.00"), AmountWithoutVAT: decimal.RequireFromString("5400.00"), AmountWithVAT: decimal.RequireFromString("5400.00")},
		},
	}
	Validate(upd)
	require.Equal(t, StatusOK, upd.ValidationStatus)
	require.Empty(t, upd.Warnings)

	// 2. Счёт на оплату без колонки кол-ва/без НДС в таблице и с «В том числе НДС» в итоге (по образцу schet.pdf).
	// В таком образце не должно быть ложной ошибки расхождения сумм НДС, а фиктивный ИНН 7722737753 должен быть пойман.
	schet := &Document{
		Header: Header{
			DocType:  DocTypeInvoice,
			Number:   "82",
			Date:     "2016-07-01",
			Currency: "RUB",
			Seller:   Counterparty{Name: `ООО "ВАСИЛЕК"`, INN: "7722737753", KPP: "773301001", BIK: "044525700"},
			Buyer:    Counterparty{Name: `ООО ЛАГУНА`, INN: "7714037378", KPP: "777550001"},
			Totals: Totals{
				VATAmount:    decimal.RequireFromString("381355.93"),
				TotalWithVAT: decimal.RequireFromString("2500000.00"),
			},
		},
		Items: []LineItem{
			{LineNo: 1, Name: "Разработка творческих идей для продуктовой линейки NMD", Price: decimal.RequireFromString("2500000.00"), AmountWithVAT: decimal.RequireFromString("2500000.00")},
		},
	}
	Validate(schet)
	for _, w := range schet.Warnings {
		require.NotEqual(t, "LINE_TOTAL_MISMATCH", w.Code)
		require.NotEqual(t, "ITEMS_SUM_VAT_MISMATCH", w.Code)
	}
	require.Equal(t, StatusErrors, schet.ValidationStatus) // из-за контрольной цифры ИНН 7722737753 / 7714037378

	// 3. ТОРГ-12 со ставкой НДС "20" без '%' и без ИНН/КПП (по образцу torg12.pdf).
	torg := &Document{
		Header: Header{
			DocType:  DocTypeTORG12,
			Number:   "157",
			Date:     "2022-11-15",
			Currency: "RUB",
			Seller:   Counterparty{Name: `ООО "Альфа"`, BIK: "044525716"},
			Buyer:    Counterparty{Name: `ООО "PPT.RU"`, BIK: "044525823"},
			Totals: Totals{
				AmountWithoutVAT: decimal.RequireFromString("20000.00"),
				VATAmount:        decimal.RequireFromString("4000.00"),
				TotalWithVAT:     decimal.RequireFromString("24000.00"),
			},
		},
		Items: []LineItem{
			{LineNo: 1, Article: "911123", Name: "Пудра сахарная", Unit: "кг", Quantity: decimal.RequireFromString("200"), Price: decimal.RequireFromString("100.00"), VATRate: "20", AmountWithoutVAT: decimal.RequireFromString("20000.00"), VATAmount: decimal.RequireFromString("4000.00"), AmountWithVAT: decimal.RequireFromString("24000.00")},
		},
	}
	Validate(torg)
	require.Equal(t, StatusOK, torg.ValidationStatus)
	require.Empty(t, torg.Warnings)
}

func TestRecognizeBytes_TwoStageOCR(t *testing.T) {
	var tasks []string
	mock := &mockLLM{
		fn: func(_ context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error) {
			tasks = append(tasks, task)
			if len(tasks) == 1 {
				require.Equal(t, llm.TaskDocuments, task)
				require.False(t, req.JSON)
				require.True(t, req.HasImages())
				require.Equal(t, "Text Recognition:", req.Messages[0].Parts[0].Text)
				return llm.ChatResponse{
					Model: "glm-ocr",
					Text:  "УПД № 255 от 20.07.2023 ООО Альфа ИНН 7727098760 Итого 18400.00",
				}, nil
			}
			require.Equal(t, llm.TaskAnalysis, task)
			require.True(t, req.JSON)
			require.False(t, req.HasImages())
			require.Contains(t, req.Messages[0].Parts[0].Text, "УПД № 255")
			return llm.ChatResponse{
				Model: "lfm3-1.7b-looped",
				Text: `{
					"header": {
						"doc_type": "УПД",
						"number": "255",
						"date": "2023-07-20",
						"seller": {"name": "ООО Альфа", "inn": "7727098760"},
						"totals": {"amount_without_vat": "18400.00", "vat_amount": "0", "total_with_vat": "18400.00"}
					},
					"items": [
						{"line_no": 1, "name": "Гвозди 200", "quantity": "50", "price": "200.00", "amount_without_vat": "10000.00", "amount_with_vat": "10000.00"},
						{"line_no": 2, "name": "Гвозди 150", "quantity": "20", "price": "150.00", "amount_without_vat": "3000.00", "amount_with_vat": "3000.00"},
						{"line_no": 3, "name": "Саморезы 50", "quantity": "30", "price": "180.00", "amount_without_vat": "5400.00", "amount_with_vat": "5400.00"}
					]
				}`,
			}, nil
		},
	}

	rec := NewRecognizer(mock, Options{TwoStageOCR: true})
	doc, err := rec.RecognizeBytes(context.Background(), "upd.png", []byte{0x89, 'P', 'N', 'G'})
	require.NoError(t, err)
	require.Equal(t, []string{llm.TaskDocuments, llm.TaskAnalysis}, tasks)
	require.Equal(t, ModeTwoStageOCR, doc.Quality.Mode)
	require.Equal(t, "glm-ocr -> lfm3-1.7b-looped", doc.Quality.Model)
	require.Equal(t, StatusOK, doc.ValidationStatus)
	require.Equal(t, "255", doc.Header.Number)
}

func TestRecognizeBytes_PaddleOCRUsesOCRPrompt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if req.Model == "paddleocr-vl-1.6" {
			var parts []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			require.NoError(t, json.Unmarshal(req.Messages[0].Content, &parts))
			require.NotEmpty(t, parts)
			require.Equal(t, "OCR:", parts[0].Text)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"Счет на оплату № 10301 от 19.11.2026\nПоставщик: Тиркабель ООО\nПокупатель: ГОУ ПГУ\n1 Прожектор 10 шт 137.97 1379.70\nИтого: 1379.70"}}]}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"header\":{\"doc_type\":\"Счет\",\"number\":\"10301\",\"date\":\"2026-11-19\"},\"items\":[{\"line_no\":1,\"name\":\"Прожектор\",\"unit\":\"шт\",\"quantity\":\"10\",\"price\":\"137.97\",\"amount_with_vat\":\"1379.70\"}]}"}}]}`))
	}))
	defer srv.Close()

	client := llm.New(llm.Config{
		Enabled: true,
		Endpoints: []llm.Endpoint{
			{Name: "paddle", Kind: llm.KindCompatible, BaseURL: srv.URL, APIKey: "lm-studio"},
		},
		Models: []llm.Model{
			{Name: "paddleocr-vl-1.6", Endpoint: "paddle", Vision: true},
			{Name: "lfm3-1.7b-looped", Endpoint: "paddle"},
		},
		Profiles: []llm.Profile{
			{Task: llm.TaskDocuments, Models: []string{"paddleocr-vl-1.6"}},
			{Task: llm.TaskAnalysis, Models: []string{"lfm3-1.7b-looped"}},
		},
	}, nil)

	rec := NewRecognizer(client, Options{TwoStageOCR: true})
	doc, err := rec.RecognizeBytes(context.Background(), "invoice.jpg", []byte{0xFF, 0xD8, 0xFF})
	require.NoError(t, err)
	require.Equal(t, "10301", doc.Header.Number)
	require.Equal(t, "paddleocr-vl-1.6 -> lfm3-1.7b-looped", doc.Quality.Model)
}

func TestVerifyAgainstText_RepairsBIKAndDetectsUngrounded(t *testing.T) {
	sourceText := `ТОВАРНАЯ НАКЛАДНАЯ № 157 от 15.11.2022
Поставщик: ООО "Альфа", ИНН 7707083893, р/с 40702898765432198765, БИК 044525716
Покупатель: ООО "Бета"
1 Пудра сахарная кг 200 100,00 20 000,00 20% 4 000,00 24 000,00
Всего по накладной 24 000,00`

	doc := &Document{
		Header: Header{
			DocType: DocTypeTORG12,
			Number:  "157",
			Date:    "2022-11-15",
			Seller: Counterparty{
				Name: `ООО "Альфа"`,
				INN:  "129344",    // модель перепутала индекс с ИНН
				BIK:  "44525716",  // потерян ведущий 0
			},
			Buyer: Counterparty{
				Name: `ООО "Бета"`,
				INN:  "9999999999", // отсутствует в исходном тексте → неподтверждённое поле
			},
			Totals: Totals{
				AmountWithoutVAT: decimal.RequireFromString("20000.00"),
				VATAmount:        decimal.RequireFromString("4000.00"),
				TotalWithVAT:     decimal.RequireFromString("24000.00"),
			},
		},
		Items: []LineItem{
			{
				LineNo:           1,
				Name:             "Пудра сахарная",
				Unit:             "кг",
				Quantity:         decimal.RequireFromString("200"),
				Price:            decimal.RequireFromString("100.00"),
				VATRate:          "20%",
				AmountWithoutVAT: decimal.RequireFromString("20000.00"),
				VATAmount:        decimal.RequireFromString("4000.00"),
				AmountWithVAT:    decimal.RequireFromString("24000.00"),
			},
		},
	}

	VerifyAgainstText(doc, sourceText)

	// БИК и ИНН продавца должны восстановиться из исходного текста.
	require.Equal(t, "044525716", doc.Header.Seller.BIK)
	require.Equal(t, "7707083893", doc.Header.Seller.INN)
	require.NotNil(t, doc.Quality.Verify)
	require.True(t, doc.Quality.Verify.Checked)
	require.GreaterOrEqual(t, doc.Quality.Verify.RepairedFields, 2)
	require.Equal(t, 1, doc.Quality.Verify.UngroundedFields)

	// Выдуманный ИНН покупателя должен быть помечен OCR_UNGROUNDED_FIELD.
	var hasUngrounded bool
	for _, w := range doc.Warnings {
		if w.Code == "OCR_UNGROUNDED_FIELD" && w.Field == "header.buyer.inn" {
			hasUngrounded = true
		}
	}
	require.True(t, hasUngrounded)
}

func TestRecognizeBytes_VerifyWithOCR_ImprovesAndPreventsRegression(t *testing.T) {
	t.Run("improves_on_recheck", func(t *testing.T) {
		calls := 0
		mock := &mockLLM{
			fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
				calls++
				if calls == 1 {
					return llm.ChatResponse{
						Model: "m1",
						Text: `{
							"header": {
								"doc_type": "Акт",
								"number": "10",
								"date": "2026-05-01",
								"seller": {"name": "ООО Тест", "inn": "7707083890"},
								"totals": {"amount_without_vat": "1000.00", "vat_amount": "0", "total_with_vat": "1200.00"}
							}
						}`,
					}, nil
				}
				require.Contains(t, req.Messages[0].Parts[0].Text, "INVALID_INN")
				return llm.ChatResponse{
					Model: "m1",
					Text: `{
						"header": {
							"doc_type": "Акт",
							"number": "10",
							"date": "2026-05-01",
							"seller": {"name": "ООО Тест", "inn": "7707083893"},
							"totals": {"amount_without_vat": "1000.00", "vat_amount": "0", "total_with_vat": "1000.00"}
						},
						"items": [
							{"line_no": 1, "name": "Услуга", "quantity": "1", "price": "1000.00", "vat_rate": "Без НДС", "amount_without_vat": "1000.00", "vat_amount": "0", "amount_with_vat": "1000.00"}
						]
					}`,
				}, nil
			},
		}

		rec := NewRecognizer(mock, Options{VerifyWithOCR: true})
		doc, err := rec.RecognizeBytes(context.Background(), "act.png", []byte{0x89, 'P', 'N', 'G'})
		require.NoError(t, err)
		require.Equal(t, 2, calls)
		require.Equal(t, StatusOK, doc.ValidationStatus)
		require.Equal(t, "7707083893", doc.Header.Seller.INN)
		require.NotNil(t, doc.Quality.Verify)
		require.True(t, doc.Quality.Verify.Attempted)
		require.True(t, doc.Quality.Verify.Improved)
	})

	t.Run("prevents_regression", func(t *testing.T) {
		calls := 0
		mock := &mockLLM{
			fn: func(_ context.Context, _ string, _ llm.ChatRequest) (llm.ChatResponse, error) {
				calls++
				if calls == 1 {
					// 1 предупреждение (нет покупателя ИНН? нет, 1 ошибка — INVALID_INN)
					return llm.ChatResponse{
						Model: "m1",
						Text: `{"header":{"doc_type":"Акт","number":"10","date":"2026-05-01","seller":{"name":"ООО Тест","inn":"7707083890"},"totals":{"total_with_vat":"100.00"}}}`,
					}, nil
				}
				// Повторный вызов ещё хуже (много ошибок) → остаётся 1-й вариант.
				return llm.ChatResponse{
					Model: "m1",
					Text: `{"header":{"doc_type":"Прочий","number":"","date":"bad-date","seller":{"name":"","inn":"bad"},"totals":{"amount_without_vat":"100","total_with_vat":"999"}}}`,
				}, nil
			},
		}

		rec := NewRecognizer(mock, Options{VerifyWithOCR: true})
		doc, err := rec.RecognizeBytes(context.Background(), "act.png", []byte{0x89, 'P', 'N', 'G'})
		require.NoError(t, err)
		require.Equal(t, 2, calls)
		require.Equal(t, "10", doc.Header.Number)
		require.NotNil(t, doc.Quality.Verify)
		require.True(t, doc.Quality.Verify.Attempted)
		require.False(t, doc.Quality.Verify.Improved)
	})
}

func TestRecognizeBytes_VariousFormats(t *testing.T) {
	makeMock := func(expectedSubstr string) *mockLLM {
		return &mockLLM{
			fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
				if expectedSubstr != "" {
					var joined string
					for _, p := range req.Messages[0].Parts {
						joined += p.Text
					}
					require.Contains(t, joined, expectedSubstr)
				}
				return llm.ChatResponse{
					Model: "test-model",
					Text:  `{"header":{"doc_type":"Акт","number":"55","date":"2026-06-01","seller":{"name":"ООО Тест","inn":"7707083893"},"totals":{"total_with_vat":"500.00"}}}`,
				}, nil
			},
		}
	}

	t.Run("xlsx", func(t *testing.T) {
		f := excelize.NewFile()
		_ = f.SetCellValue("Sheet1", "A1", "Счёт №55 от 01.06.2026")
		_ = f.SetCellValue("Sheet1", "A2", "Товар А")
		buf, err := f.WriteToBuffer()
		require.NoError(t, err)
		_ = f.Close()

		doc, err := NewRecognizer(makeMock("Счёт №55"), Options{TwoStageOCR: true}).RecognizeBytes(context.Background(), "invoice.xlsx", buf.Bytes())
		require.NoError(t, err)
		require.Equal(t, ModeDocumentText, doc.Quality.Mode)
		require.Equal(t, "55", doc.Header.Number)
	})

	t.Run("docx", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.Create("word/document.xml")
		require.NoError(t, err)
		_, err = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>Акт №55 от 01.06.2026</w:t></w:r></w:p></w:body></w:document>`))
		require.NoError(t, err)
		require.NoError(t, zw.Close())

		doc, err := NewRecognizer(makeMock("Акт №55"), Options{TwoStageOCR: true}).RecognizeBytes(context.Background(), "act.docx", buf.Bytes())
		require.NoError(t, err)
		require.Equal(t, ModeDocumentText, doc.Quality.Mode)
	})

	t.Run("rtf", func(t *testing.T) {
		rtf := `{\rtf1\ansi{\fonttbl{\f0 Arial;}}Act 55\par Total 500}`
		doc, err := NewRecognizer(makeMock("Act 55"), Options{}).RecognizeBytes(context.Background(), "doc.rtf", []byte(rtf))
		require.NoError(t, err)
		require.Equal(t, ModeDocumentText, doc.Quality.Mode)
	})

	t.Run("unknown_ext_text", func(t *testing.T) {
		doc, err := NewRecognizer(makeMock("Накладная 55"), Options{}).RecognizeBytes(context.Background(), "export.customext", []byte("Накладная 55; 500.00"))
		require.NoError(t, err)
		require.Equal(t, ModeDocumentText, doc.Quality.Mode)
	})

	t.Run("unknown_ext_png_magic", func(t *testing.T) {
		pngMagic := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
		doc, err := NewRecognizer(makeMock(""), Options{}).RecognizeBytes(context.Background(), "scan_without_ext", pngMagic)
		require.NoError(t, err)
		require.Equal(t, ModeVision, doc.Quality.Mode)
	})

	t.Run("strip_think_and_placeholders", func(t *testing.T) {
		raw := "<think>рассуждение {с фигурными скобками}</think>\n```json\n" +
			`{"header":{"doc_type":"invoice","number":"000289","date":"12.06.2026","seller":{"name":"ЗАО Милана","inn":"7717027908"},"contract":"<основание/договор>","totals":{"total_with_vat":"3000.00"}},"items":[{"line_no":"1","name":"Товар","quantity":"2","price":"1500","amount_with_vat":"3000"}],"warnings":["Нечитаемая подпись"]}` +
			"\n```"
		doc, err := ParseLLMResponse(raw)
		require.NoError(t, err)
		require.Equal(t, DocTypeInvoice, doc.Header.DocType)
		require.Equal(t, "000289", doc.Header.Number)
		require.Equal(t, "2026-06-12", doc.Header.Date)
		require.Equal(t, "", doc.Header.Contract)
		require.Len(t, doc.Items, 1)
		require.Equal(t, 1, doc.Items[0].LineNo)
		require.Len(t, doc.Warnings, 1)
		require.Equal(t, "Нечитаемая подпись", doc.Warnings[0].Message)
	})
}

func TestValueOrigin_MissingNullDashAndNeedsReviewStatus(t *testing.T) {
	t.Run("null_empty_dash_and_missing_fields_prevent_status_ok", func(t *testing.T) {
		raw := `{
			"header": {
				"doc_type": "УПД",
				"number": "УПД-100",
				"date": "2026-06-15",
				"currency": "RUB",
				"seller": {"name": "ООО Поставщик", "inn": "7707083893"},
				"buyer": {"name": "ООО Покупатель", "inn": "500100732259"},
				"totals": {"amount_without_vat": "—", "vat_amount": "-", "total_with_vat": null}
			},
			"items": [
				{
					"line_no": 1,
					"name": "Бумага А4",
					"unit": "пач",
					"quantity": null,
					"price": null,
					"amount_without_vat": "",
					"vat_amount": "—",
					"amount_with_vat": "-"
				}
			]
		}`
		doc, err := ParseLLMResponse(raw)
		require.NoError(t, err)
		Validate(doc)

		require.NotEqual(t, StatusOK, doc.ValidationStatus)
		require.Equal(t, StatusWarnings, doc.ValidationStatus)
		require.Equal(t, "Требует проверки", statusLabel(doc.ValidationStatus))

		require.Equal(t, OriginMissing, doc.Header.Totals.Origin(FieldAmountWithoutVAT))
		require.Equal(t, OriginMissing, doc.Header.Totals.Origin(FieldVATAmount))
		require.Equal(t, OriginMissing, doc.Header.Totals.Origin(FieldTotalWithVAT))

		require.Len(t, doc.Items, 1)
		it := doc.Items[0]
		require.Equal(t, OriginMissing, it.Origin(FieldQuantity))
		require.Equal(t, OriginMissing, it.Origin(FieldPrice))
		require.Equal(t, OriginMissing, it.Origin(FieldAmountWithoutVAT))
		require.Equal(t, OriginMissing, it.Origin(FieldVATAmount))
		require.Equal(t, OriginMissing, it.Origin(FieldAmountWithVAT))

		missingByField := make(map[string]int)
		for _, w := range doc.Warnings {
			if w.Code == "MISSING_REQUIRED_NUMBER" {
				missingByField[w.Field] = w.Row
			}
		}
		require.Equal(t, 1, missingByField["items[0].quantity"])
		require.Equal(t, 1, missingByField["items[0].price"])
		require.Equal(t, 1, missingByField["items[0].amount_with_vat"])
		require.Equal(t, 0, missingByField["header.totals.total_with_vat"])
		_, hasQty := missingByField["items[0].quantity"]
		_, hasPrice := missingByField["items[0].price"]
		_, hasItemSum := missingByField["items[0].amount_with_vat"]
		_, hasTotal := missingByField["header.totals.total_with_vat"]
		require.True(t, hasQty && hasPrice && hasItemSum && hasTotal)
	})

	t.Run("non_numeric_artifacts_mark_origin_missing_with_parse_warnings", func(t *testing.T) {
		raw := `{
			"header": {
				"doc_type": "Акт",
				"number": "55",
				"date": "2026-06-15",
				"seller": {"name": "ООО Поставщик", "inn": "7707083893"},
				"buyer": {"name": "ООО Покупатель", "inn": "500100732259"},
				"totals": {"total_with_vat": "по запросу"}
			},
			"items": [
				{"line_no": 1, "name": "Услуга", "quantity": "1", "price": "нечитаемо", "amount_with_vat": "100.00"}
			]
		}`
		doc, err := ParseLLMResponse(raw)
		require.NoError(t, err)
		Validate(doc)

		require.Equal(t, StatusWarnings, doc.ValidationStatus)
		require.Equal(t, OriginMissing, doc.Header.Totals.Origin(FieldTotalWithVAT))
		require.Equal(t, OriginMissing, doc.Items[0].Origin(FieldPrice))

		codes := make(map[string]bool)
		for _, w := range doc.Warnings {
			codes[w.Code] = true
		}
		require.True(t, codes["PARSE_TOTAL_NUMBER"])
		require.True(t, codes["PARSE_ITEM_NUMBER"])
		require.True(t, codes["MISSING_REQUIRED_NUMBER"])
	})

	t.Run("flex_and_lenient_decimal_distinguish_zero_missing_and_invalid", func(t *testing.T) {
		var fd flexDecimal
		require.NoError(t, fd.UnmarshalJSON([]byte(`0`)))
		require.True(t, fd.val.IsZero())
		require.Equal(t, OriginParsed, fd.effectiveOrigin())

		require.NoError(t, fd.UnmarshalJSON([]byte(`"0.00"`)))
		require.True(t, fd.val.IsZero())
		require.Equal(t, OriginParsed, fd.effectiveOrigin())

		require.NoError(t, fd.UnmarshalJSON([]byte(`null`)))
		require.Equal(t, OriginMissing, fd.effectiveOrigin())

		require.NoError(t, fd.UnmarshalJSON([]byte(`"—"`)))
		require.Equal(t, OriginMissing, fd.effectiveOrigin())

		require.Error(t, fd.UnmarshalJSON([]byte(`"мусор"`)))
		require.Equal(t, OriginMissing, fd.effectiveOrigin())

		var ld lenientDecimal
		require.NoError(t, ld.UnmarshalJSON([]byte(`"мусор"`)))
		require.Equal(t, OriginMissing, ld.effectiveOrigin())
		require.Equal(t, "мусор", ld.rawInvalid)
	})
}

func TestValueOrigin_ExplicitZeroIsParsedAndValid(t *testing.T) {
	raw := `{
		"header": {
			"doc_type": "УПД",
			"number": "ZERO-1",
			"date": "2026-06-20",
			"currency": "RUB",
			"seller": {"name": "ООО Поставщик", "inn": "7707083893"},
			"buyer": {"name": "ООО Покупатель", "inn": "500100732259"},
			"totals": {"amount_without_vat": 1000, "vat_amount": 0, "total_with_vat": 1000}
		},
		"items": [
			{
				"line_no": 1,
				"name": "Услуга без НДС",
				"unit": "шт",
				"quantity": 2,
				"price": 500,
				"vat_rate": "0%",
				"amount_without_vat": 1000,
				"vat_amount": 0,
				"amount_with_vat": 1000
			},
			{
				"line_no": 2,
				"name": "Бесплатный образец",
				"unit": "шт",
				"quantity": 1,
				"price": 0,
				"vat_rate": "0%",
				"amount_without_vat": 0,
				"vat_amount": 0,
				"amount_with_vat": 0
			}
		]
	}`

	doc, err := ParseLLMResponse(raw)
	require.NoError(t, err)
	Validate(doc)

	require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
	require.Empty(t, doc.Warnings)

	require.True(t, doc.Header.Totals.VATAmount.IsZero())
	require.Equal(t, OriginParsed, doc.Header.Totals.Origin(FieldVATAmount))
	require.True(t, doc.Items[0].VATAmount.IsZero())
	require.Equal(t, OriginParsed, doc.Items[0].Origin(FieldVATAmount))
	require.True(t, doc.Items[1].Price.IsZero())
	require.Equal(t, OriginParsed, doc.Items[1].Origin(FieldPrice))
	require.Equal(t, OriginParsed, doc.Items[1].Origin(FieldAmountWithVAT))

	// JSON-совместимость: суммы остаются читаемыми числами/строками, а метаданные лежат отдельно.
	rawOut, err := json.Marshal(doc)
	require.NoError(t, err)
	var decoded Document
	require.NoError(t, json.Unmarshal(rawOut, &decoded))
	require.Equal(t, OriginParsed, decoded.Items[1].Origin(FieldPrice))
	require.Equal(t, OriginParsed, decoded.Header.Totals.Origin(FieldVATAmount))

	// В Excel явный ноль отображается числом 0.00, а не «Не распознано».
	xlsxBytes, err := ExportDocumentExcel(doc)
	require.NoError(t, err)
	f, err := excelize.OpenReader(bytes.NewReader(xlsxBytes))
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	vatCell, err := f.GetCellValue(sheetRegistry, "N2", excelize.Options{RawCellValue: true})
	require.NoError(t, err)
	require.Equal(t, "0", vatCell)

	priceCell, err := f.GetCellValue(sheetItems, "L3", excelize.Options{RawCellValue: true})
	require.NoError(t, err)
	require.Equal(t, "0", priceCell)
}

func TestValueOrigin_ExcelComputedAndMissingDisplay(t *testing.T) {
	doc := &Document{
		Header: Header{
			DocType:  DocTypeUPD,
			Number:   "CALC-77",
			Date:     "2026-06-21",
			Currency: "RUB",
			Seller:   Counterparty{Name: "ООО Альфа", INN: "7707083893"},
			Buyer:    Counterparty{Name: "ООО Бета", INN: "500100732259"},
			Totals: Totals{
				AmountWithoutVAT: decimal.RequireFromString("1000.00"),
				VATAmount:        decimal.RequireFromString("200.00"),
				TotalWithVAT:     decimal.RequireFromString("1200.00"),
				FieldOrigins: map[string]ValueOrigin{
					FieldAmountWithoutVAT: OriginComputed,
					FieldVATAmount:        OriginParsed,
					FieldTotalWithVAT:     OriginComputed,
				},
			},
		},
		Items: []LineItem{
			{
				LineNo:           1,
				Name:             "Товар с пропущенным количеством",
				Unit:             "шт",
				Quantity:         decimal.Zero,
				Price:            decimal.RequireFromString("1000.00"),
				VATRate:          "20%",
				AmountWithoutVAT: decimal.RequireFromString("1000.00"),
				VATAmount:        decimal.RequireFromString("200.00"),
				AmountWithVAT:    decimal.RequireFromString("1200.00"),
				FieldOrigins: map[string]ValueOrigin{
					FieldQuantity:         OriginMissing,
					FieldPrice:            OriginParsed,
					FieldAmountWithoutVAT: OriginParsed,
					FieldVATAmount:        OriginParsed,
					FieldAmountWithVAT:    OriginComputed,
				},
			},
		},
		Quality: QualityMeta{SourceFile: "calc.pdf", PageCount: 1, Mode: ModeAlgo},
	}

	Validate(doc)
	require.Equal(t, StatusWarnings, doc.ValidationStatus)

	xlsxBytes, err := ExportDocumentExcel(doc)
	require.NoError(t, err)
	f, err := excelize.OpenReader(bytes.NewReader(xlsxBytes))
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	// Статус сверки отображается как «Требует проверки».
	regStatus, err := f.GetCellValue(sheetRegistry, "Q2")
	require.NoError(t, err)
	require.Equal(t, "Требует проверки", regStatus)

	// Расчётный итог сохраняет числовой формат и имеет отметку «Вычислено» в примечании и колонке.
	regTotalRaw, err := f.GetCellValue(sheetRegistry, "O2", excelize.Options{RawCellValue: true})
	require.NoError(t, err)
	require.Equal(t, "1200", regTotalRaw)

	regNote, err := f.GetCellValue(sheetRegistry, "T2")
	require.NoError(t, err)
	require.Contains(t, regNote, "Вычислено")
	require.Contains(t, regNote, "Всего с НДС")

	hdrNote, err := f.GetCellValue(sheetHeaders, "X2")
	require.NoError(t, err)
	require.Contains(t, hdrNote, "Вычислено")

	comments, err := f.GetComments(sheetRegistry)
	require.NoError(t, err)
	var hasComputedComment bool
	for _, c := range comments {
		if c.Cell == "O2" {
			for _, p := range c.Paragraph {
				if strings.Contains(p.Text, "Вычислено") {
					hasComputedComment = true
				}
			}
		}
	}
	require.True(t, hasComputedComment, "expected 'Вычислено' cell comment on O2")

	// Пропущенное поле Количество на листе «Позиции» явно отмечено, подсвечено и отражено на листе «Ошибки и сверка».
	qtyCell, err := f.GetCellValue(sheetItems, "K2")
	require.NoError(t, err)
	require.Equal(t, "Не распознано", qtyCell)

	qtyStyleID, err := f.GetCellStyle(sheetItems, "K2")
	require.NoError(t, err)
	qtyStyle, err := f.GetStyle(qtyStyleID)
	require.NoError(t, err)
	require.Contains(t, qtyStyle.Fill.Color, "FEF3C7")

	itemOriginNote, err := f.GetCellValue(sheetItems, "R2")
	require.NoError(t, err)
	require.Contains(t, itemOriginNote, "Не распознано: Количество")
	require.Contains(t, itemOriginNote, "Вычислено: Сумма с НДС")

	warnRows, err := f.GetRows(sheetWarnings)
	require.NoError(t, err)
	var foundQtyWarn bool
	for _, wr := range warnRows[1:] {
		if len(wr) >= 8 && wr[4] == "MISSING_REQUIRED_NUMBER" && wr[5] == "items[0].quantity" && strings.Contains(wr[7], "Количество") {
			foundQtyWarn = true
		}
	}
	require.True(t, foundQtyWarn, "expected MISSING_REQUIRED_NUMBER row for items[0].quantity in warnings sheet, got %+v", warnRows)
}

func makeValidTinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, img))
	return buf.Bytes()
}

func makeMixedTestPDFWithScanImagePage(t *testing.T, pageTexts []string) []byte {
	t.Helper()
	scanPNG := makeValidTinyPNG(t)
	pdf := fpdf.New("P", "mm", "A4", "")
	pdf.SetFont("Helvetica", "", 11)
	for i, txt := range pageTexts {
		pdf.AddPage()
		if txt != "" {
			pdf.MultiCell(185, 6, txt, "", "L", false)
		} else {
			name := fmt.Sprintf("scan_%d.png", i+1)
			pdf.RegisterImageOptionsReader(name, fpdf.ImageOptions{ImageType: "PNG"}, bytes.NewReader(scanPNG))
			pdf.ImageOptions(name, 10, 10, 80, 80, false, fpdf.ImageOptions{ImageType: "PNG"}, 0, "")
		}
	}
	var buf bytes.Buffer
	require.NoError(t, pdf.Output(&buf))
	return buf.Bytes()
}

func TestMixedPDF_PerPageClassification_GarbageAndBoilerplate(t *testing.T) {
	require.False(t, isMeaningfulPageText(""))
	require.False(t, isMeaningfulPageText("   \n\t  "))
	require.False(t, isMeaningfulPageText("Страница 2 из 5\nScanned by CamScanner\n01.06.2026 14:20"))
	require.False(t, isMeaningfulPageText("Page 2 of 4\nhttps://example.com/doc\n- 2 -"))
	require.False(t, isMeaningfulPageText("\uFFFD\uFFFD\uFFFD\uFFFD \uFFFD\uFFFD\uFFFD\uFFFD \uFFFD\uFFFD\uFFFD\uFFFD \uFFFD\uFFFD\uFFFD\uFFFD \uFFFD\uFFFD\uFFFD\uFFFD"))
	require.False(t, isMeaningfulPageText("\uE001\uE002\uE003\uE004\uE005\uE006\uE007\uE008 \uE009\uE00A\uE00B\uE00C\uE00D\uE00E\uE00F"))
	require.False(t, isMeaningfulPageText("!@#$%^&*()_+=-[]{}|;':\",.<>/?!@#$%^&*()"))
	require.True(t, isMeaningfulPageText("Страница 1 из 2\nУПД № 15 от 01.06.2026\nПоставщик: ООО Альфа ИНН 7707083893"))

	// Если ExtractTextBytes вернул PageCount=3, но только 1 элемент Pages, страницы 2 и 3 классифицируются как scan.
	plans, textCnt, scanCnt := classifyPDFPages(pdfimport.ExtractedText{
		PageCount: 3,
		Pages:     []string{"Invoice N 12 Date 01.06.2026 Seller OOO Vector INN 7707083893 Total 1200.00"},
		HasText:   true,
	}, nil, false)
	require.Equal(t, 1, textCnt)
	require.Equal(t, 2, scanCnt)
	require.Len(t, plans, 3)
	require.Equal(t, pdfPageText, plans[0].Kind)
	require.Equal(t, pdfPageScan, plans[1].Kind)
	require.Equal(t, pdfPageScan, plans[2].Kind)
}

func TestMixedPDF_TwoPageInvoice_PreservesOrderAcrossAllModes(t *testing.T) {
	page1Text := "INVOICE No 501 Date 15.05.2026\n" +
		"Buyer OOO Beta INN 500100732259\n" +
		"| No | Item | Unit | Qty | Price | Amount |\n" +
		"| 1 | Bolt M10 | pcs | 2 | 100.00 | 200.00 |"
	mixedPDF := makeMixedTestPDFWithScanImagePage(t, []string{page1Text, ""})
	tinyPNG := makeValidTinyPNG(t)

	installStubRender := func(t *testing.T, expectedPages []int) {
		t.Helper()
		origSpec := renderSpecificPDFPagesHook
		t.Cleanup(func() { renderSpecificPDFPagesHook = origSpec })
		renderSpecificPDFPagesHook = func(_ context.Context, _ []byte, pageNums []int, _ int, _ int) (map[int][]byte, int, bool, error) {
			require.Equal(t, expectedPages, pageNums)
			out := make(map[int][]byte, len(pageNums))
			for _, p := range pageNums {
				out[p] = tinyPNG
			}
			return out, len(pageNums) + 1, false, nil
		}
	}

	t.Run("algo_parse_merges_page1_text_and_page2_scan_in_order", func(t *testing.T) {
		installStubRender(t, []int{2})
		ocrCalls := 0
		mock := &mockLLM{
			fn: func(_ context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error) {
				ocrCalls++
				require.Equal(t, llm.TaskDocuments, task)
				require.False(t, req.JSON)
				require.True(t, req.HasImages())
				require.Equal(t, "image/png", req.Messages[0].Parts[1].MimeType)
				return llm.ChatResponse{
					Model: "glm-ocr",
					Text: `Продавец: ООО Альфа ИНН 7707083893
<table><tr><td>2</td><td>Гайка М10</td><td>шт</td><td>3</td><td>100.00</td><td>300.00</td></tr></table>
Итого без НДС: 500.00
НДС: 0.00
Всего с НДС: 500.00`,
				}, nil
			},
		}

		doc, err := NewRecognizer(mock, Options{AlgoParse: true}).RecognizeBytes(context.Background(), "mixed_upd.pdf", mixedPDF)
		require.NoError(t, err)
		require.Equal(t, 1, ocrCalls)
		require.Equal(t, ModeOCRAlgo, doc.Quality.Mode)
		require.Equal(t, 2, doc.Quality.PageCount)
		require.Empty(t, doc.Quality.FailedPages)
		require.Empty(t, doc.Quality.SkippedPages)
		require.Len(t, doc.Items, 2)
		require.Equal(t, "Bolt M10", doc.Items[0].Name)
		require.Equal(t, "Гайка М10", doc.Items[1].Name)
		require.Equal(t, "500.00", doc.Header.Totals.TotalWithVAT.StringFixed(2))
		require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
	})

	t.Run("two_stage_ocr_preserves_page_order_1_then_2", func(t *testing.T) {
		installStubRender(t, []int{2})
		calls := 0
		var stage2Prompt string
		mock := &mockLLM{
			fn: func(_ context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error) {
				calls++
				if calls == 1 {
					require.Equal(t, llm.TaskDocuments, task)
					require.False(t, req.JSON)
					require.True(t, req.HasImages())
					return llm.ChatResponse{Model: "ocr-m", Text: "| 2 | Nut M10 | pcs | 3 | 100.00 | 300.00 |\nTotal: 500.00"}, nil
				}
				require.Equal(t, llm.TaskAnalysis, task)
				require.True(t, req.JSON)
				require.False(t, req.HasImages())
				stage2Prompt = req.Messages[0].Parts[0].Text
				return llm.ChatResponse{
					Model: "json-m",
					Text: `{
						"header": {"doc_type":"СчетНаОплату","number":"501","date":"2026-05-15","seller":{"name":"ООО Альфа","inn":"7707083893"},"totals":{"amount_without_vat":"500.00","vat_amount":"0","total_with_vat":"500.00"}},
						"items": [
							{"line_no":1,"name":"Bolt M10","quantity":"2","price":"100.00","vat_rate":"Без НДС","amount_without_vat":"200.00","vat_amount":"0","amount_with_vat":"200.00"},
							{"line_no":2,"name":"Nut M10","quantity":"3","price":"100.00","vat_rate":"Без НДС","amount_without_vat":"300.00","vat_amount":"0","amount_with_vat":"300.00"}
						]
					}`,
				}, nil
			},
		}

		doc, err := NewRecognizer(mock, Options{TwoStageOCR: true}).RecognizeBytes(context.Background(), "mixed.pdf", mixedPDF)
		require.NoError(t, err)
		require.Equal(t, 2, calls)
		require.Equal(t, ModeTwoStageOCR, doc.Quality.Mode)
		p1Idx := strings.Index(stage2Prompt, "--- Страница 1 ---")
		p2Idx := strings.Index(stage2Prompt, "--- Страница 2 ---")
		require.NotEqual(t, -1, p1Idx)
		require.NotEqual(t, -1, p2Idx)
		require.Less(t, p1Idx, p2Idx)
		require.Less(t, strings.Index(stage2Prompt, "Bolt M10"), strings.Index(stage2Prompt, "Nut M10"))
		require.Len(t, doc.Items, 2)
		require.Equal(t, "Bolt M10", doc.Items[0].Name)
		require.Equal(t, "Nut M10", doc.Items[1].Name)
	})

	t.Run("standard_llm_mode_renders_scan_and_merges_ordered_pages", func(t *testing.T) {
		threePagePDF := makeMixedTestPDFWithScanImagePage(t, []string{
			"",
			"INVOICE No 501 Date 15.05.2026 Supplier Alpha Buyer Beta INN 500100732259\n| 2 | Middle Vector Item | pcs | 1 | 300.00 | 300.00 |",
			"",
		})
		origSpec := renderSpecificPDFPagesHook
		t.Cleanup(func() { renderSpecificPDFPagesHook = origSpec })
		renderSpecificPDFPagesHook = func(_ context.Context, _ []byte, pageNums []int, _ int, _ int) (map[int][]byte, int, bool, error) {
			require.Equal(t, []int{1, 3}, pageNums)
			return map[int][]byte{1: tinyPNG, 3: tinyPNG}, 3, false, nil
		}

		calls := 0
		var structuredPrompt string
		mock := &mockLLM{
			fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
				calls++
				switch calls {
				case 1:
					require.True(t, req.HasImages())
					require.Equal(t, "image/png", req.Messages[0].Parts[1].MimeType)
					require.NotEqual(t, "application/pdf", req.Messages[0].Parts[1].MimeType)
					require.Contains(t, req.Messages[0].Parts[0].Text, "страницы 1 из 3")
					return llm.ChatResponse{Model: "v-m", Text: "1 | Scan Header Item | pcs | 2 | 100.00 | 200.00"}, nil
				case 2:
					require.True(t, req.HasImages())
					require.Contains(t, req.Messages[0].Parts[0].Text, "страницы 3 из 3")
					return llm.ChatResponse{Model: "v-m", Text: "3 | Trailing Scan Item | pcs | 1 | 500.00 | 500.00\nИтого: 1000.00"}, nil
				default:
					require.True(t, req.JSON)
					require.False(t, req.HasImages())
					structuredPrompt = req.Messages[0].Parts[0].Text
					return llm.ChatResponse{
						Model: "v-m",
						Text: `{
							"header": {"doc_type":"СчетНаОплату","number":"501","date":"2026-05-15","seller":{"name":"ООО Альфа","inn":"7707083893"},"totals":{"amount_without_vat":"1000.00","vat_amount":"0","total_with_vat":"1000.00"}},
							"items": [
								{"line_no":1,"name":"Scan Header Item","quantity":"2","price":"100.00","vat_rate":"Без НДС","amount_without_vat":"200.00","vat_amount":"0","amount_with_vat":"200.00"},
								{"line_no":2,"name":"Middle Vector Item","quantity":"1","price":"300.00","vat_rate":"Без НДС","amount_without_vat":"300.00","vat_amount":"0","amount_with_vat":"300.00"},
								{"line_no":3,"name":"Trailing Scan Item","quantity":"1","price":"500.00","vat_rate":"Без НДС","amount_without_vat":"500.00","vat_amount":"0","amount_with_vat":"500.00"}
							]
						}`,
					}, nil
				}
			},
		}

		doc, err := NewRecognizer(mock, Options{}).RecognizeBytes(context.Background(), "mixed3.pdf", threePagePDF)
		require.NoError(t, err)
		require.Equal(t, 3, calls)
		require.Equal(t, ModePDFTextVision, doc.Quality.Mode)
		require.Equal(t, 3, doc.Quality.PageCount)

		p1 := strings.Index(structuredPrompt, "--- Страница 1 ---")
		p2 := strings.Index(structuredPrompt, "--- Страница 2 ---")
		p3 := strings.Index(structuredPrompt, "--- Страница 3 ---")
		require.NotEqual(t, -1, p1)
		require.NotEqual(t, -1, p2)
		require.NotEqual(t, -1, p3)
		require.Less(t, p1, p2)
		require.Less(t, p2, p3)
		require.Len(t, doc.Items, 3)
		require.Equal(t, "Scan Header Item", doc.Items[0].Name)
		require.Equal(t, "Middle Vector Item", doc.Items[1].Name)
		require.Equal(t, "Trailing Scan Item", doc.Items[2].Name)
	})
}

func TestMixedPDF_UnprocessedPages_FailedRender_OCRError_EmptyOCR_And_MaxPages(t *testing.T) {
	page1Text := "INVOICE No 502 Date 16.05.2026\n| No | Item | Unit | Qty | Price | Amount |\n| 1 | Item Page 1 | pcs | 1 | 500.00 | 500.00 |\nTotals: 500.00"
	mixedPDF := makeMixedTestPDFWithScanImagePage(t, []string{page1Text, ""})
	tinyPNG := makeValidTinyPNG(t)

	assertUnprocessedNotOK := func(t *testing.T, doc *Document, expPage int) {
		t.Helper()
		require.NotEqual(t, StatusOK, doc.ValidationStatus, "document with unprocessed page must require review")
		unproc := mergeUniqueSortedInts(doc.Quality.FailedPages, doc.Quality.SkippedPages)
		require.Contains(t, unproc, expPage)
		var foundWarn bool
		for _, w := range doc.Warnings {
			if (w.Code == "MIXED_PDF_SCANNED_PAGES_SKIPPED" || w.Code == "PDF_PAGES_UNPROCESSED") &&
				strings.Contains(w.Message, fmt.Sprintf("%d", expPage)) {
				foundWarn = true
			}
		}
		require.True(t, foundWarn, "expected unprocessed page warning mentioning %d, got %+v", expPage, doc.Warnings)

		// Повторный Validate(doc) обязан сохранить предупреждение и не вернуть StatusOK.
		Validate(doc)
		require.NotEqual(t, StatusOK, doc.ValidationStatus)
	}

	t.Run("render_failed_page2", func(t *testing.T) {
		origSpec := renderSpecificPDFPagesHook
		t.Cleanup(func() { renderSpecificPDFPagesHook = origSpec })
		renderSpecificPDFPagesHook = func(_ context.Context, _ []byte, _ []int, _ int, _ int) (map[int][]byte, int, bool, error) {
			return nil, 2, false, errors.New("rasterizer missing")
		}

		mock := &mockLLM{
			fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
				require.False(t, req.HasImages())
				require.True(t, req.JSON)
				return llm.ChatResponse{
					Model: "m1",
					Text:  `{"header":{"doc_type":"СчетНаОплату","number":"502","date":"2026-05-16","seller":{"name":"ООО Альфа","inn":"7707083893"},"totals":{"amount_without_vat":"500.00","vat_amount":"0","total_with_vat":"500.00"}},"items":[{"line_no":1,"name":"Item Page 1","quantity":"1","price":"500.00","vat_rate":"Без НДС","amount_without_vat":"500.00","vat_amount":"0","amount_with_vat":"500.00"}]}`,
				}, nil
			},
		}

		doc, err := NewRecognizer(mock, Options{}).RecognizeBytes(context.Background(), "mixed_fail_render.pdf", mixedPDF)
		require.NoError(t, err)
		require.Len(t, doc.Items, 1)
		require.Equal(t, []int{2}, doc.Quality.FailedPages)
		assertUnprocessedNotOK(t, doc, 2)
	})

	t.Run("ocr_error_page2", func(t *testing.T) {
		origSpec := renderSpecificPDFPagesHook
		t.Cleanup(func() { renderSpecificPDFPagesHook = origSpec })
		renderSpecificPDFPagesHook = func(_ context.Context, _ []byte, pageNums []int, _ int, _ int) (map[int][]byte, int, bool, error) {
			return map[int][]byte{pageNums[0]: tinyPNG}, 2, false, nil
		}

		mock := &mockLLM{
			fn: func(_ context.Context, _ string, _ llm.ChatRequest) (llm.ChatResponse, error) {
				return llm.ChatResponse{}, errors.New("vision model timeout on page 2")
			},
		}

		doc, err := NewRecognizer(mock, Options{AlgoParse: true}).RecognizeBytes(context.Background(), "mixed_ocr_err.pdf", mixedPDF)
		require.NoError(t, err)
		require.Len(t, doc.Items, 1)
		require.Equal(t, "Item Page 1", doc.Items[0].Name)
		require.Equal(t, []int{2}, doc.Quality.FailedPages)
		assertUnprocessedNotOK(t, doc, 2)
	})

	t.Run("ocr_empty_page2", func(t *testing.T) {
		origSpec := renderSpecificPDFPagesHook
		t.Cleanup(func() { renderSpecificPDFPagesHook = origSpec })
		renderSpecificPDFPagesHook = func(_ context.Context, _ []byte, pageNums []int, _ int, _ int) (map[int][]byte, int, bool, error) {
			return map[int][]byte{pageNums[0]: tinyPNG}, 2, false, nil
		}

		calls := 0
		mock := &mockLLM{
			fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
				calls++
				if calls == 1 {
					require.True(t, req.HasImages())
					return llm.ChatResponse{Model: "v-m", Text: "   "}, nil
				}
				return llm.ChatResponse{
					Model: "j-m",
					Text:  `{"header":{"doc_type":"СчетНаОплату","number":"502","date":"2026-05-16","seller":{"name":"ООО Альфа","inn":"7707083893"},"totals":{"amount_without_vat":"500.00","vat_amount":"0","total_with_vat":"500.00"}},"items":[{"line_no":1,"name":"Item Page 1","quantity":"1","price":"500.00","vat_rate":"Без НДС","amount_without_vat":"500.00","vat_amount":"0","amount_with_vat":"500.00"}]}`,
				}, nil
			},
		}

		doc, err := NewRecognizer(mock, Options{TwoStageOCR: true}).RecognizeBytes(context.Background(), "mixed_ocr_empty.pdf", mixedPDF)
		require.NoError(t, err)
		require.Equal(t, []int{2}, doc.Quality.FailedPages)
		assertUnprocessedNotOK(t, doc, 2)
	})

	t.Run("max_pdf_pages_skips_page3", func(t *testing.T) {
		threePagePDF := makeMixedTestPDFWithScanImagePage(t, []string{page1Text, "", ""})
		origSpec := renderSpecificPDFPagesHook
		t.Cleanup(func() { renderSpecificPDFPagesHook = origSpec })
		renderSpecificPDFPagesHook = func(_ context.Context, _ []byte, pageNums []int, maxPages int, _ int) (map[int][]byte, int, bool, error) {
			require.Equal(t, []int{2, 3}, pageNums)
			require.Equal(t, 1, maxPages)
			return map[int][]byte{2: tinyPNG}, 3, true, nil
		}

		mock := &mockLLM{
			fn: func(_ context.Context, _ string, _ llm.ChatRequest) (llm.ChatResponse, error) {
				return llm.ChatResponse{Model: "ocr-m", Text: "<table><tr><td>2</td><td>Item Page 2</td><td>pcs</td><td>1</td><td>100.00</td><td>100.00</td></tr></table>"}, nil
			},
		}

		doc, err := NewRecognizer(mock, Options{AlgoParse: true, MaxPDFPages: 1}).RecognizeBytes(context.Background(), "mixed_limit.pdf", threePagePDF)
		require.NoError(t, err)
		require.Equal(t, []int{3}, doc.Quality.SkippedPages)
		assertUnprocessedNotOK(t, doc, 3)
	})
}

func TestPureTextPDF_DoesNotRenderOrOCRScannedPages(t *testing.T) {
	vectorPDF := makeTestPDF(t, []string{
		"INVOICE No 700 Date 10.05.2026 Seller OOO Vector INN 7707083893\n| No | Item | Unit | Qty | Price | Amount |\n| 1 | Server 1U | pcs | 1 | 1000.00 | 1000.00 |",
		"Page 2 continuation | 2 | Cable UTP | pcs | 5 | 40.00 | 200.00 | Total: 1200.00",
	})

	origAll := renderAllPDFPagesHook
	origSpec := renderSpecificPDFPagesHook
	t.Cleanup(func() {
		renderAllPDFPagesHook = origAll
		renderSpecificPDFPagesHook = origSpec
	})
	renderAllPDFPagesHook = func(_ context.Context, _ []byte, _, _ int) (pdfRenderResult, error) {
		t.Fatal("renderAllPDFPagesHook must not be called for pure text PDF")
		return pdfRenderResult{}, nil
	}
	renderSpecificPDFPagesHook = func(_ context.Context, _ []byte, _ []int, _, _ int) (map[int][]byte, int, bool, error) {
		t.Fatal("renderSpecificPDFPagesHook must not be called for pure text PDF")
		return nil, 0, false, nil
	}

	// 1. AlgoParse: 0 обращений к LLM и 0 рендеров.
	docAlgo, err := NewRecognizer(nil, Options{AlgoParse: true}).RecognizeBytes(context.Background(), "pure_text.pdf", vectorPDF)
	require.NoError(t, err)
	require.Equal(t, ModeAlgo, docAlgo.Quality.Mode)
	require.Empty(t, docAlgo.Quality.FailedPages)
	require.Empty(t, docAlgo.Quality.SkippedPages)

	// 2. TwoStageOCR и Standard: только 1 текстовый LLM-запрос без изображений (0 OCR-вызовов сканов).
	for _, twoStage := range []bool{true, false} {
		calls := 0
		mock := &mockLLM{
			fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
				calls++
				require.False(t, req.HasImages(), "pure text PDF must not send images to OCR")
				require.True(t, req.JSON)
				return llm.ChatResponse{
					Model: "text-m",
					Text:  `{"header":{"doc_type":"СчетНаОплату","number":"700","date":"2026-05-10","seller":{"name":"ООО Вектор","inn":"7707083893"},"totals":{"amount_without_vat":"1200.00","vat_amount":"0","total_with_vat":"1200.00"}},"items":[{"line_no":1,"name":"Server 1U","quantity":"1","price":"1000.00","vat_rate":"Без НДС","amount_without_vat":"1000.00","vat_amount":"0","amount_with_vat":"1000.00"}]}`,
				}, nil
			},
		}
		doc, rErr := NewRecognizer(mock, Options{TwoStageOCR: twoStage}).RecognizeBytes(context.Background(), "pure_text.pdf", vectorPDF)
		require.NoError(t, rErr)
		require.Equal(t, 1, calls)
		require.Equal(t, ModePDFText, doc.Quality.Mode)
		require.Empty(t, doc.Quality.FailedPages)
		require.Empty(t, doc.Quality.SkippedPages)
	}
}

func TestMergeChunkDocuments_PreservesIdenticalItemsAcrossPages(t *testing.T) {
	itemOnPage1 := LineItem{
		LineNo:           1,
		Name:             "Болт М8 DIN 933",
		Unit:             "шт",
		Quantity:         decimal.NewFromInt(10),
		Price:            decimal.NewFromFloat(12.50),
		AmountWithoutVAT: decimal.NewFromFloat(104.17),
		VATAmount:        decimal.NewFromFloat(20.83),
		AmountWithVAT:    decimal.NewFromFloat(125.00),
		SourcePage:       1,
		PagePosition:     1,
	}
	itemOnPage2 := LineItem{
		LineNo:           1, // нумерация началась заново на стр. 2
		Name:             "Болт М8 DIN 933",
		Unit:             "шт",
		Quantity:         decimal.NewFromInt(10),
		Price:            decimal.NewFromFloat(12.50),
		AmountWithoutVAT: decimal.NewFromFloat(104.17),
		VATAmount:        decimal.NewFromFloat(20.83),
		AmountWithVAT:    decimal.NewFromFloat(125.00),
		SourcePage:       2,
		PagePosition:     1,
	}

	merged := mergeChunkDocuments([]chunkResult{
		{
			StartPage: 1,
			EndPage:   1,
			Doc: &Document{
				Header: Header{
					DocType: DocTypeInvoice,
					Number:  "101",
					Totals: Totals{
						AmountWithoutVAT: decimal.NewFromFloat(104.17),
						VATAmount:        decimal.NewFromFloat(20.83),
						TotalWithVAT:     decimal.NewFromFloat(125.00),
						IsPageSubtotal:   true,
					},
				},
				Items: []LineItem{itemOnPage1},
			},
		},
		{
			StartPage:    2,
			EndPage:      2,
			OverlapsPrev: false,
			Doc: &Document{
				Header: Header{
					DocType: DocTypeInvoice,
					Number:  "101",
					Totals: Totals{
						AmountWithoutVAT: decimal.NewFromFloat(208.34),
						VATAmount:        decimal.NewFromFloat(41.66),
						TotalWithVAT:     decimal.NewFromFloat(250.00),
						IsPageSubtotal:   false,
					},
				},
				Items: []LineItem{itemOnPage2},
			},
		},
	})

	require.Len(t, merged.Items, 2, "identical legitimate items on pages 1 and 2 must both survive without overlap")
	require.Equal(t, 1, merged.Items[0].LineNo)
	require.Equal(t, 2, merged.Items[1].LineNo)
	require.Equal(t, 1, merged.Items[0].SourcePage)
	require.Equal(t, 2, merged.Items[1].SourcePage)
	require.True(t, merged.Header.Totals.TotalWithVAT.Equal(decimal.NewFromFloat(250.00)))
	require.False(t, merged.Header.Totals.IsPageSubtotal)

	// Сквозной сценарий через recognizeTextChunks (с принудительным разбиением на чанки).
	calls := 0
	mock := &mockLLM{
		fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
			calls++
			if calls == 1 {
				return llm.ChatResponse{
					Model: "text-m",
					Text:  `{"header":{"doc_type":"СчетНаОплату","number":"505","date":"2026-06-01","seller":{"name":"ООО Поставщик","inn":"7707083893"},"totals":{"total_with_vat":"5000.00","is_page_subtotal":true}},"items":[{"line_no":1,"name":"Услуги хостинга","quantity":"1","price":"5000.00","vat_rate":"Без НДС","amount_without_vat":"5000.00","vat_amount":"0","amount_with_vat":"5000.00"}]}`,
				}, nil
			}
			return llm.ChatResponse{
				Model: "text-m",
				Text:  `{"header":{"doc_type":"СчетНаОплату","number":"505","date":"2026-06-01","seller":{"name":"ООО Поставщик","inn":"7707083893"},"totals":{"amount_without_vat":"10000.00","vat_amount":"0","total_with_vat":"10000.00","is_page_subtotal":false}},"items":[{"line_no":1,"name":"Услуги хостинга","quantity":"1","price":"5000.00","vat_rate":"Без НДС","amount_without_vat":"5000.00","vat_amount":"0","amount_with_vat":"5000.00"}]}`,
			}, nil
		},
	}
	rec := NewRecognizer(mock, Options{})
	chunkDoc, _, _, _, _, err := rec.recognizeTextChunks(context.Background(), "text", "two_pages.pdf", []string{"Page 1", "Page 2"}, 0, 4096)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Len(t, chunkDoc.Items, 2)
	require.Equal(t, 1, chunkDoc.Items[0].LineNo)
	require.Equal(t, 2, chunkDoc.Items[1].LineNo)
	require.Equal(t, 1, chunkDoc.Items[0].SourcePage)
	require.Equal(t, 2, chunkDoc.Items[1].SourcePage)
	require.True(t, chunkDoc.Header.Totals.TotalWithVAT.Equal(decimal.NewFromFloat(10000.00)))
}

func TestMergeChunkDocuments_DeduplicatesConfirmedOverlapOnly(t *testing.T) {
	mkItem := func(lineNo int, name string, price float64, page int) LineItem {
		p := decimal.NewFromFloat(price)
		return LineItem{
			LineNo:           lineNo,
			Name:             name,
			Unit:             "шт",
			Quantity:         decimal.NewFromInt(1),
			Price:            p,
			AmountWithoutVAT: p,
			VATAmount:        decimal.Zero,
			AmountWithVAT:    p,
			SourcePage:       page,
		}
	}

	t.Run("overlapping_boundary_with_OverlapsPrev_keeps_non_boundary_repeat", func(t *testing.T) {
		c1 := chunkResult{
			StartPage: 1,
			EndPage:   2,
			Doc: &Document{
				Header: Header{DocType: DocTypeUPD},
				Items: []LineItem{
					mkItem(1, "Позиция А", 100, 1),
					mkItem(2, "Позиция Б", 200, 2),
				},
			},
		}
		c2 := chunkResult{
			StartPage:    3,
			EndPage:      4,
			OverlapsPrev: true,
			Doc: &Document{
				Header: Header{DocType: DocTypeUPD},
				Items: []LineItem{
					mkItem(2, "Позиция Б", 200, 3), // дубль на стыке границ чанков
					mkItem(3, "Позиция А", 100, 3), // повтор не на границе — должен сохраниться
					mkItem(4, "Позиция В", 300, 4),
				},
			},
		}

		merged := mergeChunkDocuments([]chunkResult{c1, c2})
		require.Len(t, merged.Items, 4)
		require.Equal(t, "Позиция А", merged.Items[0].Name)
		require.Equal(t, "Позиция Б", merged.Items[1].Name)
		require.Equal(t, "Позиция А", merged.Items[2].Name)
		require.Equal(t, "Позиция В", merged.Items[3].Name)
		for i, it := range merged.Items {
			require.Equal(t, i+1, it.LineNo)
		}
	})

	t.Run("overlapping_page_range_2_to_3_dedups_shared_page_preserves_page3_duplicate", func(t *testing.T) {
		c1 := chunkResult{
			StartPage: 1,
			EndPage:   2,
			Doc: &Document{
				Header: Header{DocType: DocTypeUPD},
				Items: []LineItem{
					mkItem(1, "Кабель ВВГ", 50, 1),
					mkItem(2, "Автомат 16А", 150, 2),
					mkItem(3, "Автомат 16А", 150, 2), // две одинаковые строки на стр. 2
				},
			},
		}
		c2 := chunkResult{
			StartPage: 2,
			EndPage:   3,
			Doc: &Document{
				Header: Header{DocType: DocTypeUPD},
				Items: []LineItem{
					mkItem(1, "Автомат 16А", 150, 2), // перекрытая стр. 2 (нумерация внутри чанка с 1)
					mkItem(2, "Автомат 16А", 150, 2),
					mkItem(3, "Автомат 16А", 150, 3), // легитимная третья позиция на стр. 3
				},
			},
		}

		merged := mergeChunkDocuments([]chunkResult{c1, c2})
		require.Len(t, merged.Items, 4)
		require.Equal(t, "Кабель ВВГ", merged.Items[0].Name)
		require.Equal(t, 2, merged.Items[1].SourcePage)
		require.Equal(t, 2, merged.Items[2].SourcePage)
		require.Equal(t, 3, merged.Items[3].SourcePage)
		for i, it := range merged.Items {
			require.Equal(t, i+1, it.LineNo)
		}
	})

	t.Run("overlapping_page_with_middle_difference", func(t *testing.T) {
		c1 := chunkResult{
			StartPage: 1,
			EndPage:   2,
			Doc: &Document{
				Items: []LineItem{
					mkItem(1, "Т1", 10, 1),
					mkItem(2, "Т2", 20, 2),
					mkItem(3, "Т_доп", 25, 2),
					mkItem(4, "Т3", 30, 2),
				},
			},
		}
		c2 := chunkResult{
			StartPage: 2,
			EndPage:   3,
			Doc: &Document{
				Items: []LineItem{
					mkItem(2, "Т2", 20, 2),
					mkItem(4, "Т3", 30, 2),
					mkItem(5, "Т4", 40, 3),
				},
			},
		}

		merged := mergeChunkDocuments([]chunkResult{c1, c2})
		require.Len(t, merged.Items, 5)
		names := make([]string, 0, len(merged.Items))
		for _, it := range merged.Items {
			names = append(names, it.Name)
		}
		require.Equal(t, []string{"Т1", "Т2", "Т_доп", "Т3", "Т4"}, names)
	})
}

func TestPageSubtotal_DoesNotOverwriteGrandTotal(t *testing.T) {
	mkTotals := func(sum float64, isSub bool) Totals {
		d := decimal.NewFromFloat(sum)
		return Totals{
			AmountWithoutVAT: d,
			VATAmount:        decimal.Zero,
			TotalWithVAT:     d,
			IsPageSubtotal:   isSub,
			FieldOrigins: map[string]ValueOrigin{
				FieldAmountWithoutVAT: OriginParsed,
				FieldVATAmount:        OriginParsed,
				FieldTotalWithVAT:     OriginParsed,
			},
		}
	}
	mkItem := func(sum float64, page int) LineItem {
		d := decimal.NewFromFloat(sum)
		return LineItem{
			LineNo:           1,
			Name:             "Позиция",
			Quantity:         decimal.NewFromInt(1),
			Price:            d,
			AmountWithoutVAT: d,
			VATAmount:        decimal.Zero,
			AmountWithVAT:    d,
			SourcePage:       page,
			FieldOrigins: map[string]ValueOrigin{
				FieldQuantity:         OriginParsed,
				FieldPrice:            OriginParsed,
				FieldAmountWithoutVAT: OriginParsed,
				FieldVATAmount:        OriginParsed,
				FieldAmountWithVAT:    OriginParsed,
			},
		}
	}

	t.Run("chunk2_page_subtotal_does_not_overwrite_chunk1_grand_total", func(t *testing.T) {
		merged := mergeChunkDocuments([]chunkResult{
			{
				StartPage: 1,
				EndPage:   1,
				Doc: &Document{
					Header: Header{Totals: mkTotals(2500, false)},
					Items:  []LineItem{mkItem(1300, 1)},
				},
			},
			{
				StartPage: 2,
				EndPage:   2,
				Doc: &Document{
					Header: Header{Totals: mkTotals(1200, true)},
					Items:  []LineItem{mkItem(1200, 2)},
				},
			},
		})
		require.True(t, merged.Header.Totals.TotalWithVAT.Equal(decimal.NewFromInt(2500)))
		require.False(t, merged.Header.Totals.IsPageSubtotal)
	})

	t.Run("all_chunks_subtotals_aggregate_from_merged_items", func(t *testing.T) {
		merged := mergeChunkDocuments([]chunkResult{
			{
				StartPage: 1,
				EndPage:   1,
				Doc: &Document{
					Header: Header{Totals: mkTotals(1000, true)},
					Items:  []LineItem{mkItem(1000, 1)},
				},
			},
			{
				StartPage: 2,
				EndPage:   2,
				Doc: &Document{
					Header: Header{Totals: mkTotals(1500, true)},
					Items:  []LineItem{mkItem(1500, 2)},
				},
			},
		})
		require.True(t, merged.Header.Totals.TotalWithVAT.Equal(decimal.NewFromInt(2500)))
		require.Equal(t, OriginComputed, merged.Header.Totals.Origin(FieldTotalWithVAT))
		require.False(t, merged.Header.Totals.IsPageSubtotal)
	})

	t.Run("unmarked_subtotal_chunk_vs_matching_grand_total_chunk", func(t *testing.T) {
		merged := mergeChunkDocuments([]chunkResult{
			{
				StartPage: 1,
				EndPage:   1,
				Doc: &Document{
					Header: Header{Totals: mkTotals(2500, false)},
					Items:  []LineItem{mkItem(1000, 1)},
				},
			},
			{
				StartPage: 2,
				EndPage:   2,
				Doc: &Document{
					Header: Header{Totals: mkTotals(1500, false)},
					Items:  []LineItem{mkItem(1500, 2)},
				},
			},
		})
		require.True(t, merged.Header.Totals.TotalWithVAT.Equal(decimal.NewFromInt(2500)))
	})

	t.Run("algo_parser_page_subtotals_vs_document_grand_total", func(t *testing.T) {
		rawWithGrand := strings.Join([]string{
			"Счет на оплату № 42 от 10.06.2026",
			"Поставщик: ООО Альфа ИНН 7707083893",
			"Покупатель: ООО Бета ИНН 7728168971",
			"№\tНаименование\tЕд.\tКол-во\tЦена\tСумма с НДС",
			"1\tСервер\tшт\t1\t1000.00\t1000.00",
			"Итого по странице:\t\t\t\t\t1000.00",
			"2\tКоммутатор\tшт\t1\t1500.00\t1500.00",
			"Всего по листу:\t\t\t\t\t1500.00",
			"Перенос:\t\t\t\t\t1500.00",
			"Total pe pagină:\t\t\t\t\t1500.00",
			"Всего к оплате:\t\t\t\t\t2500.00",
		}, "\n")
		doc := ParseDocumentText("invoice_subtotals.txt", rawWithGrand)
		require.Len(t, doc.Items, 2)
		require.True(t, doc.Header.Totals.TotalWithVAT.Equal(decimal.NewFromInt(2500)), "got %s", doc.Header.Totals.TotalWithVAT)
		require.False(t, doc.Header.Totals.IsPageSubtotal)

		// Случай 2: общий итог указан раньше промежуточного итога следующей страницы.
		rawGrandBeforeSub := strings.Join([]string{
			"Счет № 43 от 10.06.2026",
			"Всего по документу: 2500.00",
			"Итого по странице: 1200.00",
			"Subtotal: 1200.00",
		}, "\n")
		doc2 := ParseDocumentText("invoice_grand_first.txt", rawGrandBeforeSub)
		require.True(t, doc2.Header.Totals.TotalWithVAT.Equal(decimal.NewFromInt(2500)), "got %s", doc2.Header.Totals.TotalWithVAT)
		require.False(t, doc2.Header.Totals.IsPageSubtotal)

		// Случай 3: в многостраничном тексте приведены только подитоги страниц (без итого по документу).
		rawOnlySubs := strings.Join([]string{
			"Счет № 44 от 10.06.2026",
			"№\tНаименование\tКол-во\tЦена\tСумма с НДС",
			"1\tУслуга А\t1\t1000.00\t1000.00",
			"Итого по странице:\t\t\t\t1000.00",
			"2\tУслуга Б\t1\t1500.00\t1500.00",
			"Всего по листу:\t\t\t\t1500.00",
		}, "\n")
		doc3 := ParseDocumentText("invoice_only_subs.txt", rawOnlySubs)
		require.Len(t, doc3.Items, 2)
		require.True(t, doc3.Header.Totals.TotalWithVAT.Equal(decimal.NewFromInt(2500)), "got %s", doc3.Header.Totals.TotalWithVAT)
		require.False(t, doc3.Header.Totals.IsPageSubtotal)
	})
}

func TestRecognizeVisionChunks_PreservesDuplicatesAndSubtotals(t *testing.T) {
	pngPage := makeValidTinyPNG(t)
	calls := 0
	mock := &mockLLM{
		fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
			calls++
			require.True(t, req.HasImages())
			if calls == 1 {
				return llm.ChatResponse{
					Model: "vision-m",
					Text:  `{"header":{"doc_type":"УПД","number":"77","date":"2026-06-05","totals":{"total_with_vat":"300.00","is_page_subtotal":true}},"items":[{"line_no":1,"name":"Товар Дубль","quantity":"1","price":"300.00","amount_without_vat":"300.00","vat_amount":"0","amount_with_vat":"300.00"}]}`,
				}, nil
			}
			return llm.ChatResponse{
				Model: "vision-m",
				Text:  `{"header":{"doc_type":"УПД","number":"77","date":"2026-06-05","totals":{"total_with_vat":"600.00","is_page_subtotal":false}},"items":[{"line_no":1,"name":"Товар Дубль","quantity":"1","price":"300.00","amount_without_vat":"300.00","vat_amount":"0","amount_with_vat":"300.00"}]}`,
			}, nil
		},
	}
	rec := NewRecognizer(mock, Options{})
	doc, _, _, _, _, err := rec.recognizeVisionChunks(context.Background(), "ocr", "scan.pdf", [][]byte{pngPage, pngPage}, "image/png", 0, 4096)
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Len(t, doc.Items, 2)
	require.Equal(t, 1, doc.Items[0].SourcePage)
	require.Equal(t, 2, doc.Items[1].SourcePage)
	require.Equal(t, 1, doc.Items[0].LineNo)
	require.Equal(t, 2, doc.Items[1].LineNo)
	require.True(t, doc.Header.Totals.TotalWithVAT.Equal(decimal.NewFromInt(600)))
	require.False(t, doc.Header.Totals.IsPageSubtotal)
}
