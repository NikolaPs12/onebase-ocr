package dococr

import (
	"testing"

	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestPMRSkladDocumentArchetypes_AlgoParseAndVerify(t *testing.T) {
	t.Run("1_vendor_rashodnaya_nakladnaya_to_pgu_kraski", func(t *testing.T) {
		raw := `ООО "Краски" ф.к. 0200036205 , ул Одесская 86/1, тел 0(533)5-57-25
р/с 2212160000002567 в ЗАО "Агропромбанк" г Тирасполь КУБ 16
« 24 » 11 2026
Расходная накладная № М700047
Отпущено ПГУ им. Т.Г. Шевченко
Через
<table>
  <tr>
    <th rowspan="2">№ п/п</th><th rowspan="2">Наименование</th><th rowspan="2">Ед. изм.</th><th rowspan="2">Кол-во</th>
    <th colspan="2">Цена</th><th colspan="2">Сумма</th>
  </tr>
  <tr>
    <th>Руб.</th><th>Коп.</th><th>Руб.</th><th>Коп.</th>
  </tr>
  <tr><td>1</td><td>PR3 Серебро (A1) 1,86</td><td></td><td>6</td><td>123</td><td>00</td><td>738</td><td>00</td></tr>
  <tr><td>2</td><td>PR3 Титан (A3) 1,86</td><td></td><td>3</td><td>123</td><td>00</td><td>369</td><td>00</td></tr>
  <tr><td colspan="6"></td><td>1107</td><td>00</td></tr>
</table>
Отпустил ______ Получил ______`

		doc := ParseDocumentTextWithProfile("img1.jpg", raw, ProfileAuto)
		doc.Quality.RawNotes = raw
		VerifyAgainstTextWithProfile(doc, raw, ProfileAuto)

		require.Equal(t, DocTypeOutgoingWaybill, doc.Header.DocType)
		require.Equal(t, "М700047", doc.Header.Number)
		require.Equal(t, "2026-11-24", doc.Header.Date)
		require.Equal(t, "RUB", doc.Header.Currency)
		require.Contains(t, doc.Header.Seller.Name, "Краски")
		require.Equal(t, "0200036205", doc.Header.Seller.INN)
		require.Contains(t, doc.Header.Buyer.Name, "ПГУ")
		require.Len(t, doc.Items, 2)
		require.Equal(t, "123.00", doc.Items[0].Price.StringFixed(2))
		require.Equal(t, "738.00", doc.Items[0].AmountWithVAT.StringFixed(2))
		require.Equal(t, "369.00", doc.Items[1].AmountWithVAT.StringFixed(2))
		require.Equal(t, "1107.00", doc.Header.Totals.TotalWithVAT.StringFixed(2))
		require.NotEqual(t, StatusErrors, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
	})

	t.Run("2_requisition_1_255_requested_only_qty", func(t *testing.T) {
		raw := `ПГУ им. Т.Г. Шевченко
Основной
отделение
НАКЛАДНАЯ (ТРЕБОВАНИЕ) №1 255
Основание (цель):
Кому: Учебный корпус №3    24 ноября 2026 г.
Бакалина Елена Анатольевна  Приходная № 700047 от 24.11.26
Через кого: (тел. 79612)
<table>
  <tr>
    <th rowspan="2">№</th><th rowspan="2">Наименование, сорт, размер</th><th rowspan="2">Ед. изм.</th><th rowspan="2">Номенкл. номер</th>
    <th colspan="2">Количество</th><th rowspan="2">Цена</th><th rowspan="2">Сумма</th>
  </tr>
  <tr>
    <th>Затребовано</th><th>Отпущено</th>
  </tr>
  <tr><td>1</td><td>PR 3 Титан (A3) 1,86</td><td>шт</td><td></td><td>3</td><td></td><td>123,00</td><td>369,00</td></tr>
  <tr><td colspan="7">Итого:</td><td>369,00</td></tr>
</table>
Принял (получил)
Сдал (выдал)
Кучеренко Е.С.`

		doc := ParseDocumentTextWithProfile("img2.jpg", raw, ProfileRU)
		doc.Quality.RawNotes = raw
		VerifyAgainstTextWithProfile(doc, raw, ProfileRU)

		require.Equal(t, DocTypeRequisition, doc.Header.DocType)
		require.Equal(t, "1 255", doc.Header.Number)
		require.Equal(t, "2026-11-24", doc.Header.Date)
		require.Equal(t, "Учебный корпус №3", doc.Header.Department)
		require.Equal(t, "Бакалина Елена Анатольевна", doc.Header.MOL)
		require.Equal(t, "79612", doc.Header.Phone)
		require.Equal(t, "Кучеренко Е.С.", doc.Header.IssuedBy)
		require.Equal(t, "Приходная № 700047 от 24.11.26", doc.Header.BaseDocument)
		require.Empty(t, doc.Header.Contract)
		require.Len(t, doc.Items, 1)
		require.Equal(t, "3", doc.Items[0].Quantity.String())
		require.Equal(t, "123.00", doc.Items[0].Price.StringFixed(2))
		require.Equal(t, "369.00", doc.Items[0].AmountWithVAT.StringFixed(2))
		require.Equal(t, "369.00", doc.Header.Totals.TotalWithVAT.StringFixed(2))
		require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
	})

	t.Run("3_requisition_1_183_issued_qty_and_purpose", func(t *testing.T) {
		raw := `Т.Г. Шевченко Приднестровский государственный университет
отделение Основной
НАКЛАДНАЯ (ТРЕБОВАНИЕ) №1 183
Приходная № ЦБТ00028378 от 19.11.26   19 ноября 2026 г.
Назначение (цель): УХС
Кому: Самодурова Ирина Борисовна
<table>
  <tr>
    <th rowspan="2">Наименование, сорт, размер</th><th rowspan="2">Ед. изм.</th><th rowspan="2">Номенкл номер</th>
    <th rowspan="2">Запросовано</th><th rowspan="2">Количество Отпущено</th><th rowspan="2">Цена</th><th rowspan="2">Сумма</th>
  </tr>
  <tr></tr>
  <tr><td>Прожектор светодиодный 50W AC85-265V 6000K IP100LM/W 203*157*25 Grey (IP66/60) (TR0336-2602)</td><td>шт</td><td></td><td></td><td>10</td><td>137,97</td><td>1 379,70</td></tr>
  <tr><td colspan="6">Итого:</td><td>1 379,70</td></tr>
</table>
Сдал (выдал)
Кучеренко Е.С.`

		doc := ParseDocumentTextWithProfile("img3.jpg", raw, ProfileAuto)
		doc.Quality.RawNotes = raw
		VerifyAgainstTextWithProfile(doc, raw, ProfileAuto)

		require.Equal(t, DocTypeRequisition, doc.Header.DocType)
		require.Equal(t, "1 183", doc.Header.Number)
		require.Equal(t, "2026-11-19", doc.Header.Date)
		require.Equal(t, "Приходная № ЦБТ00028378 от 19.11.26", doc.Header.BaseDocument)
		require.Equal(t, "УХС", doc.Header.PaymentPurpose)
		require.Equal(t, "Самодурова Ирина Борисовна", doc.Header.MOL)
		require.Equal(t, "Кучеренко Е.С.", doc.Header.IssuedBy)
		require.Len(t, doc.Items, 1)
		require.Equal(t, "10", doc.Items[0].Quantity.String())
		require.Equal(t, "137.97", doc.Items[0].Price.StringFixed(2))
		require.Equal(t, "1379.70", doc.Items[0].AmountWithVAT.StringFixed(2))
		require.Equal(t, "1379.70", doc.Header.Totals.TotalWithVAT.StringFixed(2))
		require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
	})

	t.Run("4_schet_faktura_700054_hyphen_sums", func(t *testing.T) {
		raw := `ООО "Краски" ф.к. 0200036205
Адрес: г. Тирасполь ул. Одесская 86/1, тел.: 5-57-25
Р/с № 2212160000002567 в ЗАО "Агропромбанк" г. Тирасполь КУБ 16
СЧЕТ-ФАКТУРА № 700054 от 24 Ноября 2026 г.
Плательщик: ПГУ им.Т.Г.Шевченко
<table>
  <tr><th>№</th><th>Наименование товара</th><th>Ед. измерения</th><th>Кол-во</th><th>Цена, руб. ПМР</th><th>Сумма, руб. ПМР</th></tr>
  <tr><td>1</td><td>5450 PR3 Серебро (A1) 1,86m</td><td>шт.</td><td>6</td><td>123-00</td><td>738-00</td></tr>
  <tr><td>2</td><td>5452 PR3 Титан (A3) 1,86m</td><td>шт.</td><td>3</td><td>123-00</td><td>369-00</td></tr>
  <tr><td colspan="5">Итого:</td><td>1107-00</td></tr>
</table>`

		doc := ParseDocumentTextWithProfile("img4.jpg", raw, ProfileRU)
		doc.Quality.RawNotes = raw
		VerifyAgainstTextWithProfile(doc, raw, ProfileRU)

		require.Equal(t, DocTypeInvoiceVAT, doc.Header.DocType)
		require.Equal(t, "700054", doc.Header.Number)
		require.Equal(t, "2026-11-24", doc.Header.Date)
		require.Equal(t, "RUB", doc.Header.Currency)
		require.Contains(t, doc.Header.Seller.Name, "Краски")
		require.Equal(t, "0200036205", doc.Header.Seller.INN)
		require.Contains(t, doc.Header.Buyer.Name, "ПГУ")
		require.Len(t, doc.Items, 2)
		require.Equal(t, "123.00", doc.Items[0].Price.StringFixed(2))
		require.Equal(t, "738.00", doc.Items[0].AmountWithVAT.StringFixed(2))
		require.Equal(t, "369.00", doc.Items[1].AmountWithVAT.StringFixed(2))
		require.Equal(t, "1107.00", doc.Header.Totals.TotalWithVAT.StringFixed(2))
		require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
	})

	t.Run("5_and_6_tirkabel_invoice_and_trikomplekt_prihodnaya", func(t *testing.T) {
		inv := `Счет на оплату № ЦБТ00010301 от 19 ноября 2026 г.
Поставщик: Тиркабель ООО, ф/к 0200045688
Покупатель: ГОУ "Приднестровский государственный университет им Т.Г. Шевченко", ф/к 0200015584
<table>
  <tr><th>Артикул</th><th>Товары (работы, услуги)</th><th>Кол-во</th><th>Ед.</th><th>Цена</th><th>Сумма</th></tr>
  <tr><td>TR0336-2602</td><td>Прожектор светодиодный 50W AC85-265V 6500K</td><td>10</td><td>шт</td><td>137.97</td><td>1 379.70</td></tr>
  <tr><td colspan="5">Итого:</td><td>1 379.70</td></tr>
</table>`
		docInv := ParseDocumentTextWithProfile("img5.jpg", inv, ProfileAuto)
		docInv.Quality.RawNotes = inv
		VerifyAgainstTextWithProfile(docInv, inv, ProfileAuto)
		require.Equal(t, DocTypeInvoice, docInv.Header.DocType)
		require.Equal(t, "ЦБТ00010301", docInv.Header.Number)
		require.Equal(t, "2026-11-19", docInv.Header.Date)
		require.Contains(t, docInv.Header.Seller.Name, "Тиркабель")
		require.Equal(t, "0200045688", docInv.Header.Seller.INN)
		require.Equal(t, "0200015584", docInv.Header.Buyer.INN)
		require.Equal(t, "1379.70", docInv.Header.Totals.TotalWithVAT.StringFixed(2))
		require.Equal(t, StatusOK, docInv.ValidationStatus, "warnings: %+v", docInv.Warnings)

		prih := `Приходная накладная № ЦБТ00028378 от 19 ноября 2026 г.
Покупатель: ГОУ "Приднестровский государственный университет им. Т.Г. Шевченко"
Поставщик: ООО "Трикомплект Тирасполь"
<table>
  <tr><th>№</th><th>Артикул</th><th>Товар</th><th>Количество</th><th>Цена</th><th>Сумма</th></tr>
  <tr><td>1</td><td>TR0336-2602</td><td>Прожектор светодиодный 50W</td><td>10</td><td>137,97</td><td>1 379,70</td></tr>
  <tr><td colspan="5">Итого:</td><td>1 379,70</td></tr>
</table>`
		docPrih := ParseDocumentTextWithProfile("img6.jpg", prih, ProfileRU)
		docPrih.Quality.RawNotes = prih
		VerifyAgainstTextWithProfile(docPrih, prih, ProfileRU)
		require.Equal(t, DocTypeIncomingWaybill, docPrih.Header.DocType)
		require.Equal(t, "ЦБТ00028378", docPrih.Header.Number)
		require.Contains(t, docPrih.Header.Seller.Name, "Трикомплект")
		require.Contains(t, docPrih.Header.Buyer.Name, "университет")
		require.Equal(t, "1379.70", docPrih.Header.Totals.TotalWithVAT.StringFixed(2))
		require.Equal(t, StatusOK, docPrih.ValidationStatus, "warnings: %+v", docPrih.Warnings)
	})

	t.Run("7_schet_700054_spaced_date_and_hyphen_sums", func(t *testing.T) {
		raw := `ООО "Краски" ф.к. 0200036205 , ул Одесская 86/1 , тел 0(533)5-57-25
ЗАО "Агропромбанк" г. Тирасполь КУБ 16
р/с 2212160000002567
Счет № 700054 от 24 11 2026г.
Плательщик: ПГУ им. Т.Г. Шевченко
<table>
  <tr><th>№ п/п</th><th>Наименование</th><th>Кол-во</th><th>Ед.изм.</th><th>Цена, руб.</th><th>Сумма, руб.</th></tr>
  <tr><td>1</td><td>PR3 Серебро (A1) 1,86</td><td>6</td><td></td><td>123-00</td><td>738-00</td></tr>
  <tr><td>2</td><td>PR3 Титан (A3) 1,86</td><td>3</td><td></td><td>123-00</td><td>369-00</td></tr>
  <tr><td colspan="5">Итого:</td><td>1107-00</td></tr>
</table>`

		doc := ParseDocumentTextWithProfile("img7.jpg", raw, ProfileRU)
		doc.Quality.RawNotes = raw
		VerifyAgainstTextWithProfile(doc, raw, ProfileRU)
		require.Equal(t, DocTypeInvoice, doc.Header.DocType)
		require.Equal(t, "700054", doc.Header.Number)
		require.Equal(t, "2026-11-24", doc.Header.Date)
		require.Equal(t, "0200036205", doc.Header.Seller.INN)
		require.Equal(t, "1107.00", doc.Header.Totals.TotalWithVAT.StringFixed(2))
		require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
	})
}

func TestPaddleOCRRealOutputsAndLFM3HallucinationCleanup(t *testing.T) {
	t.Run("otsl_table_doc5_and_lfm3_cleanup", func(t *testing.T) {
		rawOCR := `Товар отпускается по факту прихода денег на р/с Поставщика, самовывозом.
Сч. № 2212160000010706
Счет на оплату № ЦЕТ00010301 от 19 ноября 2026 г.
Тиркабель ООО, ф/к 0200045688
ГОУ "Приднестровский государственный университет им Т.Г. Шевченко", фих 0200015584
Товары (работы, услуги)<fcel>Кол-во<fcel>Ед.<fcel>Цена<fcel>Сумма:<nl><fcel>Артикул<fcel>Прожектор светодинный 50W AC85-265V 6500K<fcel>10<fcel>137.97<fcel>1 379,70<nl><fcel>ТВ0336-2602<fcel>90-100LM/W, 203*157*25, Grey IP66(50)(TR0336-2602)<ecel><ecel><ecel><nl><fcel>Истого: 1 379,70<lcel><lcel><lcel><lcel><nl>`
		normalized := normalizeScanOCRText(rawOCR)
		require.Contains(t, normalized, "<table>")
		require.Contains(t, normalized, "Итого: 1 379,70")

		algoDoc := ParseDocumentTextWithProfile("doc5_schet.jpg", normalized, ProfileRU)
		require.Equal(t, DocTypeInvoice, algoDoc.Header.DocType)
		require.Equal(t, "ЦЕТ00010301", algoDoc.Header.Number)
		require.Contains(t, algoDoc.Header.Seller.Name, "Тиркабель")
		require.Equal(t, "0200045688", algoDoc.Header.Seller.INN)
		require.Contains(t, algoDoc.Header.Buyer.Name, "Приднестровский")
		require.Equal(t, "0200015584", algoDoc.Header.Buyer.INN)
		require.Len(t, algoDoc.Items, 1)
		require.Equal(t, "10", algoDoc.Items[0].Quantity.String())
		require.Equal(t, "137.97", algoDoc.Items[0].Price.StringFixed(2))
		require.Equal(t, "1379.70", algoDoc.Items[0].AmountWithVAT.StringFixed(2))

		// Эмулируем реальные живые галлюцинации LFM3 поверх этого текста:
		// "Сч. № 2212160000010706" в номере, перепутанные стороны, ф/к в КПП, телефоны в БИК, MODEL_UNREADABLE.
		llmDoc := &Document{
			Header: Header{
				DocType: DocTypeInvoice,
				Number:  "Сч. № 2212160000010706",
				Date:    "2026-11-19",
				Seller: Counterparty{
					Name: `ГОУ "Приднестровский государственный университет им Т.Г. Шевченко"`,
					INN:  "0200015584",
					KPP:  "0200045688",
					BIK:  "53363330077007016677762648",
				},
				Buyer: Counterparty{
					Name: "Шевченко И. Е.",
					INN:  "0200045688",
					BIK:  "53363330077007016677762648",
				},
				Totals: Totals{
					AmountWithoutVAT: decimal.RequireFromString("1379.70"),
					TotalWithVAT:     decimal.RequireFromString("1379.70"),
				},
			},
			Items: []LineItem{
				{
					LineNo: 1, Name: "Прожектор", Unit: "шт", Quantity: decimal.RequireFromString("10"),
					Price: decimal.RequireFromString("137.97"), VATRate: "22%",
					AmountWithoutVAT: decimal.RequireFromString("1379.70"),
					VATAmount:        decimal.RequireFromString("304.34"),
					AmountWithVAT:    decimal.RequireFromString("1684.04"),
				},
				{
					LineNo: 2, Name: "90-100LM/W", Quantity: decimal.RequireFromString("1"),
					Price: decimal.RequireFromString("203.25"), AmountWithVAT: decimal.RequireFromString("248.04"),
				},
			},
			Warnings: []Warning{{Severity: SeverityWarn, Code: "MODEL_UNREADABLE"}},
		}
		backfillHeaderFromAlgo(llmDoc, "doc5_schet.jpg", normalized, ProfileRU)
		VerifyAgainstTextWithProfile(llmDoc, normalized, ProfileRU)
		require.Equal(t, "ЦЕТ00010301", llmDoc.Header.Number)
		require.Contains(t, llmDoc.Header.Seller.Name, "Тиркабель")
		require.Equal(t, "0200045688", llmDoc.Header.Seller.INN)
		require.Empty(t, llmDoc.Header.Seller.KPP)
		require.Empty(t, llmDoc.Header.Seller.BIK)
		require.Contains(t, llmDoc.Header.Buyer.Name, "Приднестровский")
		require.Equal(t, "0200015584", llmDoc.Header.Buyer.INN)
		require.Empty(t, llmDoc.Header.Buyer.BIK)
		require.Len(t, llmDoc.Items, 1)
		require.Equal(t, "1379.70", llmDoc.Items[0].AmountWithVAT.StringFixed(2))
		require.Equal(t, StatusOK, llmDoc.ValidationStatus, "warnings: %+v", llmDoc.Warnings)
	})

	t.Run("plain_inline_doc6_and_sparse_requisition_doc3", func(t *testing.T) {
		rawDoc6 := `Приходная накладная № ЦБТ00028378 от 19 ноября 2026 г.
Покупатель: ГОУ "Приднестровский государственный университет им. Т.Г. Шевченко"
Поставщик: ООО "Трикомплект Тирасполь"
Товар:
№ Артикул Товар Количество Цена Сумма
Прожектор светодиодный 50W 1 TR0336-2602 AC85-265V 6000K IP100LM/W 203*157*25 10 шт 137,97 1 379,70 Grey (IP66/60) (TR0336-2620)
Итого: 1 379,70`
		llmDoc6 := &Document{
			Header: Header{
				DocType:      DocTypeIncomingWaybill,
				Number:       "ЦЕТ00028378",
				Date:         "2026-11-19",
				Seller:       Counterparty{Name: `ООО "Трикомплект Тирасполь"`, INN: "85265600010020315725", KPP: "AC85-265V 6000K IP100LM/W 203*157*25"},
				Buyer:        Counterparty{Name: "ПГУ", INN: "105678"},
				Phone:        "123-456-78",
				BaseDocument: "Приходная № 700047 от 24.11.26",
				Totals:       Totals{AmountWithoutVAT: decimal.RequireFromString("1379.70"), TotalWithVAT: decimal.RequireFromString("1379.70")},
			},
			Items: []LineItem{{
				LineNo: 1, Name: "Прожектор светодиодный 50W", Unit: "шт",
				Quantity: decimal.RequireFromString("10"), Price: decimal.RequireFromString("137.97"),
				VATRate: "22%", AmountWithoutVAT: decimal.RequireFromString("1379.70"),
				VATAmount: decimal.RequireFromString("304.34"), AmountWithVAT: decimal.RequireFromString("1684.04"),
			}},
			Warnings: []Warning{{Severity: SeverityWarn, Code: "MODEL_UNREADABLE"}},
		}
		backfillHeaderFromAlgo(llmDoc6, "doc6_prihod.jpg", rawDoc6, ProfileRU)
		VerifyAgainstTextWithProfile(llmDoc6, rawDoc6, ProfileRU)
		require.Equal(t, "ЦБТ00028378", llmDoc6.Header.Number)
		require.Empty(t, llmDoc6.Header.Seller.INN)
		require.Empty(t, llmDoc6.Header.Seller.KPP)
		require.Empty(t, llmDoc6.Header.Phone)
		require.Empty(t, llmDoc6.Header.BaseDocument)
		require.Len(t, llmDoc6.Items, 1)
		require.Equal(t, "1379.70", llmDoc6.Items[0].AmountWithVAT.StringFixed(2))
		require.Equal(t, StatusOK, llmDoc6.ValidationStatus, "warnings: %+v", llmDoc6.Warnings)

		rawDoc3 := `Т.Г. Шевченко
Приднестровский государственный университет
отделение
Основной
НАКЛАДНАЯ (ТРЕБОВАНИЕ) №1 183
Приходная № ЦБТ00028378 от 19.11.26
19 ноября 2026 г.
Назначение (цель): УХС
Кому: Самодурова Ирина Борисовна
Наименование, сорт, размер
Прожектор светодиодный 50W AC85-265V 6000K
IP100LM/W 203*157*25 Grey (IP66/60)
(TR0336-2602)
Раздел
Источник
Учреждение
Принял (получил) _____
Сдал (выдал)
Кучеренко Е.С.
УТВЕРЖДАЮ
167
112
Запросовано
10
137,97
Итого: 1379,70`
		llmDoc3 := &Document{
			Header: Header{
				DocType:        DocTypeRequisition,
				Number:         "183",
				Date:           "2026-11-19",
				Seller:         Counterparty{Name: "Т.Г. Шевченко", INN: "10"},
				Buyer:          Counterparty{Name: "Кучеренко Е.С.", INN: "137"},
				Department:     "Основной",
				MOL:            "Приднестровский государственный университет",
				IssuedBy:       "УТВЕРЖДАЮ",
				PaymentPurpose: "УХС",
				Totals:         Totals{TotalWithVAT: decimal.RequireFromString("1379.70")},
			},
			Items: []LineItem{{
				LineNo: 1, Name: "Приходная накладная", Unit: "ШТ",
				Quantity: decimal.RequireFromString("1"), Price: decimal.RequireFromString("137.97"),
				VATRate: "Без НДС", AmountWithoutVAT: decimal.RequireFromString("1379.70"),
				VATAmount: decimal.Zero, AmountWithVAT: decimal.RequireFromString("1379.70"),
			}},
			Warnings: []Warning{{Severity: SeverityWarn, Code: "MODEL_UNREADABLE"}},
		}
		backfillHeaderFromAlgo(llmDoc3, "doc3_trebovanie.jpg", rawDoc3, ProfileRU)
		VerifyAgainstTextWithProfile(llmDoc3, rawDoc3, ProfileRU)
		require.Equal(t, "1 183", llmDoc3.Header.Number)
		require.Equal(t, "Самодурова Ирина Борисовна", llmDoc3.Header.MOL)
		require.Equal(t, "Кучеренко Е.С.", llmDoc3.Header.IssuedBy)
		require.Contains(t, llmDoc3.Header.BaseDocument, "ЦБТ00028378")
		require.Empty(t, llmDoc3.Header.Seller.INN)
		require.Empty(t, llmDoc3.Header.Buyer.Name)
		require.Empty(t, llmDoc3.Header.Buyer.INN)
		require.Len(t, llmDoc3.Items, 1)
		require.Contains(t, llmDoc3.Items[0].Name, "Прожектор")
		require.Equal(t, "10", llmDoc3.Items[0].Quantity.String())
		require.Equal(t, "137.97", llmDoc3.Items[0].Price.StringFixed(2))
		require.Equal(t, StatusOK, llmDoc3.ValidationStatus, "warnings: %+v", llmDoc3.Warnings)
	})

	t.Run("doc3_trebovanie_layout2_misaligned_itogo_and_schet_account_prefix", func(t *testing.T) {
		rawDoc3B := `Т.Г. Шевченко
Приднестровский государственный
университет
отделение
Основной
НАКЛАДНАЯ (ТРЕБОВАНИЕ) №1 183
Приходная № ЦБТ00028378 от 19.11.26
19 ноября 2026 г.
УХС
Наименование, сорт, размер
Раздел
Источник
Учреждение
Склад
Вид
Балансовная
Код
Статья
Ед.
Номенкл
Запросовано
Стопыл
Отпущено
Цена
Сумма
Итого: 137,97
Прожектор светодиодный 50W AC85-265V 6000K
IP100LM/W 203*157*25 Grey (IP66/60)
ШТ
10
1 379,70
Принял (получил) _____
Сдал (выдал)
Кучеренко Е.С.
УТВЕРЖДАЮ`

		llmDoc3B := &Document{
			Header: Header{
				DocType:        DocTypeRequisition,
				Number:         "1 183",
				Date:           "2026-11-19",
				Buyer:          Counterparty{Name: "Кучеренко Е.С."},
				Department:     "Основной",
				MOL:            "Самодурова Ирина Борисовна",
				IssuedBy:       "Кучеренко Е.С.",
				PaymentPurpose: "УХС",
				BaseDocument:   "Приходная № ЦБТ00028378 от 19.11.26",
				Totals:         Totals{TotalWithVAT: decimal.RequireFromString("1379.70")},
			},
			Items: []LineItem{{
				LineNo: 1, Name: "Прожектор светодиодный 50W AC85-265V 6000K IP100LM/W", Unit: "шт",
				Quantity: decimal.RequireFromString("13797"), Price: decimal.RequireFromString("25.77"),
				VATRate: "Без НДС", AmountWithoutVAT: decimal.RequireFromString("379.70"), AmountWithVAT: decimal.RequireFromString("379.70"),
			}},
		}
		backfillHeaderFromAlgo(llmDoc3B, "doc3_trebovanie.jpg", rawDoc3B, ProfileRU)
		VerifyAgainstTextWithProfile(llmDoc3B, rawDoc3B, ProfileRU)
		require.Len(t, llmDoc3B.Items, 1)
		require.Contains(t, llmDoc3B.Items[0].Name, "Прожектор светодиодный 50W")
		require.Equal(t, "10", llmDoc3B.Items[0].Quantity.String())
		require.Equal(t, "137.97", llmDoc3B.Items[0].Price.StringFixed(2))
		require.Equal(t, "1379.70", llmDoc3B.Items[0].AmountWithVAT.StringFixed(2))
		require.Equal(t, "1379.70", llmDoc3B.Header.Totals.TotalWithVAT.StringFixed(2))
		require.NotEqual(t, StatusErrors, llmDoc3B.ValidationStatus, "warnings: %+v", llmDoc3B.Warnings)

		require.True(t, ocrIsBankAccountOrPrefixedNum("Счет № 2212160000010706"))
	})
}
