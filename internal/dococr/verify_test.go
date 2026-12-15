package dococr

import (
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func baseValidDocForVerify(total float64) *Document {
	tDec := decimal.NewFromFloat(total)
	return &Document{
		Header: Header{
			DocType:  DocTypeUPD,
			Number:   "12345",
			Date:     "2026-06-15",
			Currency: "RUB",
			Seller: Counterparty{
				Name: `ООО "Альфа"`,
				INN:  "7707083893",
			},
			Buyer: Counterparty{
				Name: `ООО "Бета"`,
				INN:  "500100732259",
			},
			Totals: Totals{
				TotalWithVAT: tDec,
				FieldOrigins: map[string]ValueOrigin{
					FieldTotalWithVAT: OriginParsed,
				},
			},
		},
		Items: []LineItem{
			{
				LineNo:        1,
				Name:          "Товар 1",
				Unit:          "шт",
				Quantity:      decimal.NewFromInt(1),
				Price:         tDec,
				AmountWithVAT: tDec,
			},
		},
	}
}

func hasWarning(doc *Document, code, field string) bool {
	for _, w := range doc.Warnings {
		if w.Code == code && (field == "" || w.Field == field) {
			return true
		}
	}
	return false
}

func TestVerifyAgainstText_AmountTokenBoundariesAndPrecision(t *testing.T) {
	t.Run("23_99_not_grounded_by_23_inside_12345_or_integer_23", func(t *testing.T) {
		require.False(t, containsDigits("Документ № 12345", "23"))
		require.False(t, containsDigits("Документ № 12345", "234"))
		require.True(t, containsDigits("Документ № 12345", "12345"))

		source := `Счет № 12345 от 15.06.2026
Продавец: ООО "Альфа", ИНН 7707083893
Покупатель: ООО "Бета", ИНН 500100732259
Итого к оплате: 23`

		doc := baseValidDocForVerify(23.99)
		VerifyAgainstText(doc, source)

		require.False(t, amountInText(source, decimal.RequireFromString("23.99")))
		require.Equal(t, StatusWarnings, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
		require.True(t, hasWarning(doc, "OCR_UNGROUNDED_FIELD", "header.totals.total_with_vat"))
	})

	t.Run("inn_substring_23_in_12345_never_matches_amount", func(t *testing.T) {
		source := `Документ № 12345 от 15.06.2026
Продавец: ООО "Альфа", ИНН 7707083893
Покупатель: ООО "Бета", ИНН 500100732259
Итого: 100.00`

		doc := baseValidDocForVerify(23.99)
		VerifyAgainstText(doc, source)

		require.Equal(t, StatusWarnings, doc.ValidationStatus)
		require.True(t, hasWarning(doc, "OCR_UNGROUNDED_FIELD", "header.totals.total_with_vat"))
	})
}

func TestVerifyAgainstText_NumberFormatNormalization(t *testing.T) {
	cases := []struct {
		name      string
		totalLine string
	}{
		{name: "space_thousands_comma_decimal", totalLine: "Итого к оплате: 1 234,50 руб."},
		{name: "nbsp_thousands_comma_decimal", totalLine: "Всего к оплате: 1\u00A0234,50"},
		{name: "plain_dot_decimal", totalLine: "Итого к оплате: 1234.50"},
		{name: "eu_dot_thousands_comma_decimal", totalLine: "Итого к оплате: 1.234,50"},
		{name: "us_comma_thousands_dot_decimal", totalLine: "Total spre plată: 1,234.50"},
		{name: "apostrophe_thousands_dot_decimal", totalLine: "Всего к оплате: 1'234.50"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := "Счет № 12345 от 15.06.2026\n" +
				"Продавец: ООО \"Альфа\", ИНН 7707083893\n" +
				"Покупатель: ООО \"Бета\", ИНН 500100732259\n" +
				tc.totalLine

			doc := baseValidDocForVerify(1234.50)
			VerifyAgainstText(doc, source)

			require.True(t, amountInText(source, decimal.RequireFromString("1234.50")))
			require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
			require.Empty(t, doc.Warnings)
			require.Equal(t, 0, doc.Quality.Verify.UngroundedFields)
		})
	}

	t.Run("amount_without_vat_and_vat_amount_checked_with_labels", func(t *testing.T) {
		source := `УПД № 12345 от 15.06.2026
Продавец: ООО "Альфа", ИНН 7707083893
Покупатель: ООО "Бета", ИНН 500100732259
Итого без НДС: 1 000,00
В том числе НДС (20%): 200,00
Всего к оплате: 1 200,00`

		doc := baseValidDocForVerify(1200.00)
		doc.Header.Totals.AmountWithoutVAT = decimal.RequireFromString("1000.00")
		doc.Header.Totals.VATAmount = decimal.RequireFromString("200.00")
		doc.Items[0].Price = decimal.RequireFromString("1000.00")
		doc.Items[0].VATRate = "20%"
		doc.Items[0].AmountWithoutVAT = decimal.RequireFromString("1000.00")
		doc.Items[0].VATAmount = decimal.RequireFromString("200.00")
		doc.Items[0].AmountWithVAT = decimal.RequireFromString("1200.00")

		VerifyAgainstText(doc, source)
		require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)

		// Подмена НДС при наличии явной строки «В том числе НДС: 200,00» должна ловиться.
		docBadVAT := baseValidDocForVerify(1200.00)
		docBadVAT.Header.Totals.AmountWithoutVAT = decimal.RequireFromString("1000.00")
		docBadVAT.Header.Totals.VATAmount = decimal.RequireFromString("300.00")
		VerifyAgainstText(docBadVAT, source)
		require.True(t, hasWarning(docBadVAT, "OCR_UNGROUNDED_FIELD", "header.totals.vat_amount"))
	})
}

func TestVerifyAgainstText_AmountRequiresSummaryLabel(t *testing.T) {
	source := `УПД № 12345 от 15.06.2026
Продавец: ООО "Альфа", ИНН 7707083893
Покупатель: ООО "Бета", ИНН 500100732259
Договор № 1234.50 от 01.01.2026
Тел.: +7 (495) 1234.50
Итого по странице: 1234.50`

	doc := baseValidDocForVerify(1234.50)
	VerifyAgainstText(doc, source)

	require.False(t, amountInText(source, decimal.RequireFromString("1234.50")))
	require.Equal(t, StatusWarnings, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
	require.True(t, hasWarning(doc, "OCR_UNGROUNDED_FIELD", "header.totals.total_with_vat"))
}

func TestVerifyAgainstText_CounterpartyBlockIsolation(t *testing.T) {
	t.Run("buyer_bik_and_inn_never_confirm_or_fill_seller", func(t *testing.T) {
		source := `Счет № 12345 от 15.06.2026
Поставщик: ООО "Альфа"
Покупатель: ООО "Бета", ИНН 500100732259, КПП 500101001, БИК 044525225, р/с 40702810900000001234
Всего к оплате: 1000.00`

		// 1) У продавца поля пусты/невалидны → реквизиты покупателя НЕ подставляются.
		docRepair := baseValidDocForVerify(1000.00)
		docRepair.Header.Seller.INN = ""
		docRepair.Header.Seller.KPP = ""
		docRepair.Header.Seller.BIK = ""
		docRepair.Header.Seller.Account = ""
		VerifyAgainstText(docRepair, source)

		require.Empty(t, docRepair.Header.Seller.INN)
		require.Empty(t, docRepair.Header.Seller.KPP)
		require.Empty(t, docRepair.Header.Seller.BIK)
		require.Empty(t, docRepair.Header.Seller.Account)

		// 2) Модель ошибочно переписала реквизиты покупателя в продавца → НЕ подтверждается в блоке продавца.
		docCross := baseValidDocForVerify(1000.00)
		docCross.Header.Seller.INN = "500100732259"
		docCross.Header.Seller.BIK = "044525225"
		docCross.Header.Seller.KPP = "500101001"
		docCross.Header.Seller.Account = "40702810900000001234"
		VerifyAgainstText(docCross, source)

		require.True(t, hasWarning(docCross, "OCR_UNGROUNDED_FIELD", "header.seller.inn"))
		require.True(t, hasWarning(docCross, "OCR_UNGROUNDED_FIELD", "header.seller.kpp"))
		require.True(t, hasWarning(docCross, "OCR_UNGROUNDED_FIELD", "header.seller.bik"))
		require.True(t, hasWarning(docCross, "OCR_UNGROUNDED_FIELD", "header.seller.account"))
		require.Equal(t, StatusWarnings, docCross.ValidationStatus)
	})

	t.Run("seller_bik_inn_never_confirm_or_fill_buyer", func(t *testing.T) {
		source := `УПД № 12345 от 15.06.2026
Furnizor: ООО "Альфа", ИНН 7707083893, БИК 044525716
Cumpărător: ООО "Бета"
Total spre plată: 1 234,50`

		doc := baseValidDocForVerify(1234.50)
		doc.Header.Buyer.INN = "7707083893"
		doc.Header.Buyer.BIK = "044525716"
		VerifyAgainstText(doc, source)

		require.True(t, hasWarning(doc, "OCR_UNGROUNDED_FIELD", "header.buyer.inn"))
		require.True(t, hasWarning(doc, "OCR_UNGROUNDED_FIELD", "header.buyer.bik"))
	})

	t.Run("unlabeled_text_disables_blind_autorepair", func(t *testing.T) {
		source := `Документ № 12345 от 15.06.2026
ООО "Альфа" ИНН 7707083893 БИК 044525716
ООО "Бета" ИНН 500100732259 БИК 044525225
Итого: 1000.00`

		doc := baseValidDocForVerify(1000.00)
		doc.Header.Seller.BIK = ""
		doc.Header.Buyer.BIK = ""
		VerifyAgainstText(doc, source)

		require.Empty(t, doc.Header.Seller.BIK)
		require.Empty(t, doc.Header.Buyer.BIK)
		require.Equal(t, 0, doc.Quality.Verify.RepairedFields)
	})

	t.Run("inline_and_html_two_column_blocks_stay_isolated", func(t *testing.T) {
		source := `УПД № 12345 от 15.06.2026
<table><tr><td>Продавец: ООО "Альфа", ИНН 7707083893, БИК 044525716</td><td>Покупатель: ООО "Бета", ИНН 500100732259, БИК 044525225</td></tr></table>
Всего к оплате: 1000.00`

		doc := baseValidDocForVerify(1000.00)
		doc.Header.Seller.BIK = "044525225" // БИК из блока покупателя
		VerifyAgainstText(doc, source)

		require.True(t, hasWarning(doc, "OCR_UNGROUNDED_FIELD", "header.seller.bik"))
		require.False(t, hasWarning(doc, "OCR_UNGROUNDED_FIELD", "header.seller.inn"))
	})
}

func TestVerifyAgainstText_AmbiguousCandidatesRequireManualReview(t *testing.T) {
	t.Run("multiple_valid_inns_in_seller_block", func(t *testing.T) {
		source := `УПД № 12345 от 15.06.2026
Продавец: ООО "Альфа", ИНН 7707083893, филиал ИНН 7727098760
Покупатель: ООО "Бета", ИНН 500100732259
Всего к оплате: 1000.00`

		// При пустом/незаполненном ИНН продавца поле НЕ подставляется вслепую и уходит в ручную проверку.
		docEmpty := baseValidDocForVerify(1000.00)
		docEmpty.Header.Seller.INN = ""
		VerifyAgainstText(docEmpty, source)

		require.Empty(t, docEmpty.Header.Seller.INN)
		require.Equal(t, StatusWarnings, docEmpty.ValidationStatus, "warnings: %+v", docEmpty.Warnings)
		require.True(t, hasWarning(docEmpty, "OCR_AMBIGUOUS_FIELD", "header.seller.inn"))
	})

	t.Run("multiple_valid_biks_in_buyer_block_prevents_repair", func(t *testing.T) {
		source := `Счет № 12345 от 15.06.2026
Продавец: ООО "Альфа", ИНН 7707083893
Покупатель: ООО "Бета", ИНН 500100732259, БИК 044525716, резервный БИК 044525225
Итого к оплате: 1000.00`

		doc := baseValidDocForVerify(1000.00)
		doc.Header.Buyer.BIK = ""
		VerifyAgainstText(doc, source)

		require.Empty(t, doc.Header.Buyer.BIK)
		require.Equal(t, StatusWarnings, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
		require.True(t, hasWarning(doc, "OCR_AMBIGUOUS_FIELD", "header.buyer.bik"))
	})

	t.Run("multiple_conflicting_grand_totals_require_manual_review", func(t *testing.T) {
		source := `Счет № 12345 от 15.06.2026
Продавец: ООО "Альфа", ИНН 7707083893
Покупатель: ООО "Бета", ИНН 500100732259
Итого к оплате: 1000.00
Всего к оплате: 1500.00`

		doc := baseValidDocForVerify(1000.00)
		VerifyAgainstText(doc, source)

		require.Equal(t, StatusWarnings, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
		require.True(t, hasWarning(doc, "OCR_AMBIGUOUS_FIELD", "header.totals.total_with_vat"))
	})
}
