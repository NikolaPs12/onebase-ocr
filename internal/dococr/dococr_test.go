package dococr

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-pdf/fpdf"
	"github.com/ivantit66/onebase/internal/llm"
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
				Model: "google/gemma-4-e2b",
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
	require.Equal(t, "glm-ocr -> google/gemma-4-e2b", doc.Quality.Model)
	require.Equal(t, StatusOK, doc.ValidationStatus)
	require.Equal(t, "255", doc.Header.Number)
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
