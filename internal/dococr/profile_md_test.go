package dococr

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/ivantit66/onebase/internal/llm"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

type profileMockLLM struct {
	fn func(ctx context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error)
}

func (m *profileMockLLM) Run(ctx context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error) {
	return m.fn(ctx, task, req)
}

func hasWarningCode(warnings []Warning, code string) bool {
	for _, w := range warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}

func TestProfile_NormalizeProfile(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", ProfileRU},
		{"ru", ProfileRU},
		{"RUS", ProfileRU},
		{"rf", ProfileRU},
		{"md", ProfileMD},
		{"Moldova", ProfileMD},
		{"RO", ProfileMD},
		{"auto", ProfileAuto},
	}
	for _, tc := range cases {
		got, err := NormalizeProfile(tc.in)
		require.NoError(t, err, "input=%q", tc.in)
		require.Equal(t, tc.want, got, "input=%q", tc.in)
	}

	_, err := NormalizeProfile("de")
	require.Error(t, err)
}

func TestProfileMD_RomanianFacturaFiscala_AlgoAndExcel(t *testing.T) {
	raw := `
<p>Factură fiscală Seria AAF Nr. 004512 din 14 martie 2025</p>
<p>Furnizor: SRL "MoldAgro Plus", IDNO 1002600001234, IBAN MD24AG000225100013104168, BIC AGRNMD2X</p>
<p>Cumpărător: SRL "Chisinau Market", Cod fiscal 1015600005678, IBAN MD72EX000000225198765432, BIC EXBMMD22</p>
<table>
  <tr>
    <th>Nr.</th>
    <th>Denumirea mărfii</th>
    <th>UM</th>
    <th>Cantitatea</th>
    <th>Prețul</th>
    <th>Cota TVA</th>
    <th>Suma fără TVA</th>
    <th>Suma TVA</th>
    <th>Total spre plată</th>
  </tr>
  <tr>
    <td>1</td>
    <td>Mere proaspete</td>
    <td>kg</td>
    <td>10</td>
    <td>20.00</td>
    <td>8%</td>
    <td>200.00</td>
    <td>16.00</td>
    <td>216.00</td>
  </tr>
  <tr>
    <td>2</td>
    <td>Servicii logistice</td>
    <td>serv</td>
    <td>1</td>
    <td>500.00</td>
    <td>20%</td>
    <td>500.00</td>
    <td>100.00</td>
    <td>600.00</td>
  </tr>
  <tr>
    <td>3</td>
    <td>Ambalaj returnabil</td>
    <td>buc</td>
    <td>5</td>
    <td>10.00</td>
    <td>fără TVA</td>
    <td>50.00</td>
    <td>0.00</td>
    <td>50.00</td>
  </tr>
  <tr>
    <td colspan="6">Total spre plată (lei / MDL):</td>
    <td>750.00</td>
    <td>116.00</td>
    <td>866.00</td>
  </tr>
</table>
`
	rec := NewRecognizer(nil, Options{Profile: ProfileMD, AlgoParse: true})
	doc, err := rec.RecognizeBytes(context.Background(), "factura_fiscala.html", []byte(raw))
	require.NoError(t, err)

	require.Equal(t, ProfileMD, doc.Quality.Profile)
	require.Equal(t, DocTypeFiscalInvoice, doc.Header.DocType)
	require.Equal(t, "004512", doc.Header.Number)
	require.Equal(t, "2025-03-14", doc.Header.Date)
	require.Equal(t, "MDL", doc.Header.Currency)

	require.Equal(t, `SRL "MoldAgro Plus"`, doc.Header.Seller.Name)
	require.Equal(t, "1002600001234", doc.Header.Seller.INN)
	require.Equal(t, "MD24AG000225100013104168", doc.Header.Seller.Account)
	require.Equal(t, "AGRNMD2X", doc.Header.Seller.BIK)

	require.Equal(t, `SRL "Chisinau Market"`, doc.Header.Buyer.Name)
	require.Equal(t, "1015600005678", doc.Header.Buyer.INN)
	require.Equal(t, "MD72EX000000225198765432", doc.Header.Buyer.Account)
	require.Equal(t, "EXBMMD22", doc.Header.Buyer.BIK)

	require.Len(t, doc.Items, 3)
	require.Equal(t, "8%", doc.Items[0].VATRate)
	require.Equal(t, "20%", doc.Items[1].VATRate)
	require.Equal(t, "Без НДС", doc.Items[2].VATRate)

	require.True(t, doc.Header.Totals.AmountWithoutVAT.Equal(decimal.RequireFromString("750")))
	require.True(t, doc.Header.Totals.VATAmount.Equal(decimal.RequireFromString("116")))
	require.True(t, doc.Header.Totals.TotalWithVAT.Equal(decimal.RequireFromString("866")))
	require.Equal(t, StatusOK, doc.ValidationStatus, "warnings=%+v", doc.Warnings)

	xlsxBytes, err := ExportDocumentExcel(doc)
	require.NoError(t, err)
	wb, err := excelize.OpenReader(bytes.NewReader(xlsxBytes))
	require.NoError(t, err)
	defer func() { _ = wb.Close() }()

	regRows, err := wb.GetRows(sheetRegistry)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(regRows), 2)
	require.Contains(t, strings.Join(regRows[1], "|"), "MDL")
}

func TestProfileMDAndAuto_RussianMoldovanNakladnaya_LLMAndVerify(t *testing.T) {
	sourceText := `Налоговая накладная № MD-778 от 05.04.2025
Поставщик: ООО "Днестр-Трейд", Фискальный код 1002600001234, IBAN MD24AG000225100013104168, SWIFT AGRNMD2X
Покупатель: SRL "Nord-Vest", IDNO 1015600005678, IBAN MD72EX000000225198765432, BIC EXBMMD22
Товар: Мука пшеничная, Кол-во 100, Цена 12.00, НДС 8%, Сумма без НДС 1200.00, Сумма НДС 96.00, Всего 1296.00 леев
Итого к оплате: 1200.00, НДС 96.00, Всего 1296.00 леев`

	llmJSON := `{
		"header": {
			"doc_type": "Налоговая накладная",
			"number": "MD-778",
			"date": "2025-04-05",
			"currency": "лей",
			"seller": {
				"name": "ООО \"Днестр-Трейд\"",
				"inn": "1002600001234",
				"account": "MD24 AG00 0225 1000 1310 4168",
				"bik": "agrnmd2x"
			},
			"buyer": {
				"name": "SRL \"Nord-Vest\"",
				"inn": "1015600005678",
				"account": "MD72EX000000225198765432",
				"bik": "EXBMMD22"
			},
			"totals": {
				"amount_without_vat": 1200.00,
				"vat_amount": 96.00,
				"total_with_vat": 1296.00
			}
		},
		"items": [
			{
				"line_no": 1,
				"name": "Мука пшеничная",
				"unit": "шт",
				"quantity": 100,
				"price": 12.00,
				"amount_without_vat": 1200.00,
				"vat_rate": "8%",
				"vat_amount": 96.00,
				"amount_with_vat": 1296.00
			}
		]
	}`

	for _, prof := range []string{ProfileMD, ProfileAuto} {
		t.Run("profile_"+prof, func(t *testing.T) {
			var capturedSystem string
			rec := NewRecognizer(&profileMockLLM{
				fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
					capturedSystem = req.System
					return llm.ChatResponse{Model: "mock-llm", Text: llmJSON}, nil
				},
			}, Options{Profile: prof})

			doc, err := rec.RecognizeBytes(context.Background(), "nakladnaya.txt", []byte(sourceText))
			require.NoError(t, err)
			require.Equal(t, prof, doc.Quality.Profile)
			require.Contains(t, capturedSystem, "IDNO")
			require.Contains(t, capturedSystem, "IBAN")
			if prof == ProfileAuto {
				require.Contains(t, capturedSystem, "kpp (9 цифр)")
			}

			require.Equal(t, DocTypeFiscalInvoice, doc.Header.DocType)
			require.Equal(t, "MDL", doc.Header.Currency)
			require.Equal(t, "1002600001234", doc.Header.Seller.INN)
			require.Equal(t, "MD24AG000225100013104168", doc.Header.Seller.Account)
			require.Equal(t, "AGRNMD2X", doc.Header.Seller.BIK)
			require.Equal(t, StatusOK, doc.ValidationStatus, "warnings=%+v", doc.Warnings)
		})
	}
}

func TestCurrency_NeverDefaultsToRUB_MissingCurrencyWarningAndExcel(t *testing.T) {
	llmNoCur := `{
		"header": {
			"doc_type": "Factură fiscală",
			"number": "FF-10",
			"date": "2025-02-01",
			"seller": {"name": "SRL Test", "inn": "1002600001234"},
			"buyer": {"name": "SRL Client", "inn": "1015600005678"},
			"totals": {"amount_without_vat": 100.00, "vat_amount": 20.00, "total_with_vat": 120.00}
		},
		"items": [
			{"line_no": 1, "name": "Service", "quantity": 1, "price": 100.00, "amount_without_vat": 100.00, "vat_rate": "20%", "vat_amount": 20.00, "amount_with_vat": 120.00}
		]
	}`
	parsed, err := ParseLLMResponse(llmNoCur)
	require.NoError(t, err)
	require.Empty(t, parsed.Header.Currency, "ParseLLMResponse must not substitute RUB when currency is absent")

	// Слова «юбилей»/«аллея» и номер дома «643» не должны ложно определяться как MDL или RUB.
	noCurrencyText := `Factură fiscală Nr. FF-10 din 01.02.2025
str. Jubilării / юбилейная аллея 643
Furnizor: SRL Test, IDNO 1002600001234
Cumpărător: SRL Client, IDNO 1015600005678
Poziția 1: Service, qty 1, preț 100.00, TVA 20%, Suma 100.00, Suma TVA 20.00, Total 120.00
Total spre plată: 120.00`

	for _, prof := range []string{ProfileMD, ProfileAuto} {
		algoDoc := ParseDocumentTextWithProfile("nocur.txt", noCurrencyText, prof)
		require.Empty(t, algoDoc.Header.Currency, "profile=%s must keep missing currency empty", prof)

		rec := NewRecognizer(&profileMockLLM{
			fn: func(_ context.Context, _ string, _ llm.ChatRequest) (llm.ChatResponse, error) {
				return llm.ChatResponse{Model: "mock-llm", Text: llmNoCur}, nil
			},
		}, Options{Profile: prof})

		doc, err := rec.RecognizeBytes(context.Background(), "nocur.txt", []byte(noCurrencyText))
		require.NoError(t, err)
		require.Empty(t, doc.Header.Currency)
		require.Equal(t, StatusWarnings, doc.ValidationStatus)
		require.True(t, hasWarningCode(doc.Warnings, "MISSING_CURRENCY"))

		xlsxBytes, err := ExportDocumentExcel(doc)
		require.NoError(t, err)
		wb, err := excelize.OpenReader(bytes.NewReader(xlsxBytes))
		require.NoError(t, err)
		regRows, err := wb.GetRows(sheetRegistry)
		require.NoError(t, err)
		require.Contains(t, strings.Join(regRows[1], "|"), "Не определена")
		hdrRows, err := wb.GetRows(sheetHeaders)
		require.NoError(t, err)
		require.Contains(t, strings.Join(hdrRows[1], "|"), "Не определена")
		_ = wb.Close()
	}
}

func TestProfileValidation_IDNO_IBAN_BIC_AndCrossPartyVerify(t *testing.T) {
	t.Run("invalid MD requisites caught", func(t *testing.T) {
		doc := &Document{
			Header: Header{
				DocType:  DocTypeFiscalInvoice,
				Number:   "01",
				Date:     "2025-03-01",
				Currency: "MDL",
				Seller: Counterparty{
					Name:    "SRL Bad",
					INN:     "7707083893",               // 10-значный РФ ИНН недопустим как IDNO
					Account: "MD99AG000225100013104168", // неверная контрольная сумма IBAN
					BIK:     "AB",                       // некорректный SWIFT/BIC
				},
				Buyer: Counterparty{
					Name: "SRL OK",
					INN:  "0000000000000", // нулевой IDNO недопустим
				},
				Totals: Totals{
					AmountWithoutVAT: decimal.NewFromInt(100),
					VATAmount:        decimal.NewFromInt(20),
					TotalWithVAT:     decimal.NewFromInt(120),
				},
			},
			Items: []LineItem{{
				LineNo:           1,
				Name:             "Товар",
				Quantity:         decimal.NewFromInt(1),
				Price:            decimal.NewFromInt(100),
				AmountWithoutVAT: decimal.NewFromInt(100),
				VATRate:          "20%",
				VATAmount:        decimal.NewFromInt(20),
				AmountWithVAT:    decimal.NewFromInt(120),
			}},
		}
		ValidateWithProfile(doc, ProfileMD)
		require.Equal(t, StatusErrors, doc.ValidationStatus)

		var errFields []string
		for _, w := range doc.Warnings {
			if w.Severity == SeverityError {
				errFields = append(errFields, w.Field)
			}
		}
		require.Contains(t, errFields, "header.seller.inn")
		require.Contains(t, errFields, "header.seller.account")
		require.Contains(t, errFields, "header.seller.bik")
		require.Contains(t, errFields, "header.buyer.inn")
	})

	t.Run("cross-party and ambiguous IDNO verify", func(t *testing.T) {
		text := `Factură fiscală Nr. 55 din 10.03.2025
Furnizor: SRL Alpha, IDNO 1002600001234, IBAN MD24AG000225100013104168, BIC AGRNMD2X
Cumpărător: SRL Beta, IDNO 1015600005678, IBAN MD72EX000000225198765432, BIC EXBMMD22
Total spre plată: 120.00 MDL`

		// 1) При пустом/битом IDNO продавца добирается IDNO только из блока Furnizor.
		docRepair := &Document{
			Header: Header{
				DocType:  DocTypeFiscalInvoice,
				Number:   "55",
				Date:     "2025-03-10",
				Currency: "MDL",
				Seller: Counterparty{
					Name:    "SRL Alpha",
					INN:     "100260",
					Account: "MD24AG000225100013104168",
					BIK:     "AGRNMD2X",
				},
				Buyer: Counterparty{
					Name:    "SRL Beta",
					INN:     "1015600005678",
					Account: "MD72EX000000225198765432",
					BIK:     "EXBMMD22",
				},
				Totals: Totals{
					AmountWithoutVAT: decimal.NewFromInt(100),
					VATAmount:        decimal.NewFromInt(20),
					TotalWithVAT:     decimal.NewFromInt(120),
				},
			},
			Items: []LineItem{{
				LineNo:           1,
				Name:             "Услуга",
				Quantity:         decimal.NewFromInt(1),
				Price:            decimal.NewFromInt(100),
				AmountWithoutVAT: decimal.NewFromInt(100),
				VATRate:          "20%",
				VATAmount:        decimal.NewFromInt(20),
				AmountWithVAT:    decimal.NewFromInt(120),
			}},
		}
		VerifyAgainstTextWithProfile(docRepair, text, ProfileMD)
		require.Equal(t, "1002600001234", docRepair.Header.Seller.INN)
		require.Equal(t, "1015600005678", docRepair.Header.Buyer.INN)
		require.Equal(t, StatusOK, docRepair.ValidationStatus, "warnings=%+v", docRepair.Warnings)

		// 2) Если в блоке продавца стоит валидный IDNO покупателя, он НЕ подтверждается (идёт на ручную сверку).
		docCross := &Document{
			Header: Header{
				DocType:  DocTypeFiscalInvoice,
				Number:   "55",
				Date:     "2025-03-10",
				Currency: "MDL",
				Seller: Counterparty{
					Name:    "SRL Alpha",
					INN:     "1015600005678", // IDNO покупателя
					Account: "MD24AG000225100013104168",
					BIK:     "AGRNMD2X",
				},
				Buyer: Counterparty{
					Name:    "SRL Beta",
					INN:     "1015600005678",
					Account: "MD72EX000000225198765432",
					BIK:     "EXBMMD22",
				},
				Totals: Totals{
					AmountWithoutVAT: decimal.NewFromInt(100),
					VATAmount:        decimal.NewFromInt(20),
					TotalWithVAT:     decimal.NewFromInt(120),
				},
			},
			Items: []LineItem{{
				LineNo:           1,
				Name:             "Услуга",
				Quantity:         decimal.NewFromInt(1),
				Price:            decimal.NewFromInt(100),
				AmountWithoutVAT: decimal.NewFromInt(100),
				VATRate:          "20%",
				VATAmount:        decimal.NewFromInt(20),
				AmountWithVAT:    decimal.NewFromInt(120),
			}},
		}
		VerifyAgainstTextWithProfile(docCross, text, ProfileMD)
		require.True(t, hasWarningCode(docCross.Warnings, "OCR_UNGROUNDED_FIELD"))
		require.Equal(t, StatusWarnings, docCross.ValidationStatus)

		ambiguousText := `Factură fiscală Nr. 56 din 10.03.2025
Furnizor: SRL Alpha, IDNO 1002600001234, filiala Cod fiscal 1003600009999
Cumpărător: SRL Beta, IDNO 1015600005678
Total spre plată: 120.00 MDL`
		docAmb := &Document{
			Header: Header{
				DocType:  DocTypeFiscalInvoice,
				Number:   "56",
				Date:     "2025-03-10",
				Currency: "MDL",
				Seller:   Counterparty{Name: "SRL Alpha", INN: "9999999999999"},
				Buyer:    Counterparty{Name: "SRL Beta", INN: "1015600005678"},
				Totals: Totals{
					AmountWithoutVAT: decimal.NewFromInt(100),
					VATAmount:        decimal.NewFromInt(20),
					TotalWithVAT:     decimal.NewFromInt(120),
				},
			},
			Items: []LineItem{{
				LineNo:           1,
				Name:             "Услуга",
				Quantity:         decimal.NewFromInt(1),
				Price:            decimal.NewFromInt(100),
				AmountWithoutVAT: decimal.NewFromInt(100),
				VATRate:          "20%",
				VATAmount:        decimal.NewFromInt(20),
				AmountWithVAT:    decimal.NewFromInt(120),
			}},
		}
		VerifyAgainstTextWithProfile(docAmb, ambiguousText, ProfileMD)
		require.Equal(t, "9999999999999", docAmb.Header.Seller.INN, "ambiguous IDNO must not be silently overwritten")
		require.True(t, hasWarningCode(docAmb.Warnings, "OCR_AMBIGUOUS_FIELD"))
	})
}
