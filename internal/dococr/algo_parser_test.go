package dococr

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"

	"github.com/ivantit66/onebase/internal/llm"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

func TestParseDocumentText_HTMLTableInvoice(t *testing.T) {
	raw := `
<p>Счет на оплату № 000289 от 12.06.2026</p>
<p>Поставщик: ЗАО "Милана", ИНН 7707083893, КПП 773601001, БИК 044525225, р/с 40702810900000001234</p>
<p>Покупатель: ООО "Чемпион", ИНН 500100732259</p>
<p>Основание: Договор № 10 от 01.01.2026</p>
<table>
  <tr>
    <th>№</th>
    <th>Наименование товара</th>
    <th>Ед.</th>
    <th>Кол-во</th>
    <th>Цена</th>
    <th>НДС</th>
    <th>Сумма без НДС</th>
    <th>Сумма НДС</th>
    <th>Всего с НДС</th>
  </tr>
  <tr>
    <td>1</td>
    <td>Монитор 17" Samsung 710N</td>
    <td>шт</td>
    <td>5</td>
    <td>500.00</td>
    <td>20%</td>
    <td>2500.00</td>
    <td>500.00</td>
    <td>3000.00</td>
  </tr>
  <tr>
    <td>2</td>
    <td>Принтер HP LaserJet 1020</td>
    <td>шт</td>
    <td>2</td>
    <td>4000.00</td>
    <td>20%</td>
    <td>8000.00</td>
    <td>1600.00</td>
    <td>9600.00</td>
  </tr>
  <tr>
    <td colspan="6">Итого:</td>
    <td>10500.00</td>
    <td>2100.00</td>
    <td>12600.00</td>
  </tr>
</table>
`
	doc := ParseDocumentText("invoice.gif", raw)
	VerifyAgainstText(doc, raw)

	require.Equal(t, DocTypeInvoice, doc.Header.DocType)
	require.Equal(t, "000289", doc.Header.Number)
	require.Equal(t, "2026-06-12", doc.Header.Date)
	require.Equal(t, "RUB", doc.Header.Currency)
	require.Equal(t, `ЗАО "Милана"`, doc.Header.Seller.Name)
	require.Equal(t, "7707083893", doc.Header.Seller.INN)
	require.Equal(t, "773601001", doc.Header.Seller.KPP)
	require.Equal(t, "044525225", doc.Header.Seller.BIK)
	require.Equal(t, `ООО "Чемпион"`, doc.Header.Buyer.Name)
	require.Equal(t, "500100732259", doc.Header.Buyer.INN)
	require.Contains(t, doc.Header.Contract, "Договор № 10")

	require.Len(t, doc.Items, 2)
	require.Equal(t, `Монитор 17" Samsung 710N`, doc.Items[0].Name)
	require.Equal(t, "3000", doc.Items[0].AmountWithVAT.String())
	require.Equal(t, "9600", doc.Items[1].AmountWithVAT.String())

	require.Equal(t, "10500", doc.Header.Totals.AmountWithoutVAT.String())
	require.Equal(t, "2100", doc.Header.Totals.VATAmount.String())
	require.Equal(t, "12600", doc.Header.Totals.TotalWithVAT.String())
	require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
}

func TestParseDocumentText_MarkdownTableWithRuDateAndGluedINNKPP(t *testing.T) {
	raw := `
Универсальный передаточный документ № 255 от 15 мая 2026 г.
Продавец: ООО "Альфа", ИНН/КПП 7707083893/773601001
Покупатель: ООО "Бета", ИНН 7707083893773601001

| № п/п | Наименование | Ед. изм. | Количество | Цена | Ставка НДС | Стоимость без налога | Сумма налога | Стоимость с налогом |
|---|---|---|---|---|---|---|---|---|
| 1 | 2 | 3 | 4 | 5 | 6 | 7 | 8 | 9 |
| 1 | Ноутбук ThinkPad | шт | 1 | 50 000,00 | 20% | 50 000,00 | 10 000,00 | 60 000,00 |

Всего к оплате: 60 000,00
В том числе НДС: 10 000,00
`
	doc := ParseDocumentText("upd.png", raw)
	Validate(doc)

	require.Equal(t, DocTypeUPD, doc.Header.DocType)
	require.Equal(t, "255", doc.Header.Number)
	require.Equal(t, "2026-05-15", doc.Header.Date)
	require.Equal(t, "7707083893", doc.Header.Seller.INN)
	require.Equal(t, "773601001", doc.Header.Seller.KPP)
	// Склеенные 19 цифр ИНН+КПП корректно разделяются на 10 + 9.
	require.Equal(t, "7707083893", doc.Header.Buyer.INN)
	require.Equal(t, "773601001", doc.Header.Buyer.KPP)
	require.Len(t, doc.Items, 1)
	require.Equal(t, "Ноутбук ThinkPad", doc.Items[0].Name)
	require.Equal(t, "60000", doc.Header.Totals.TotalWithVAT.String())
	require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
}

func TestRecognizer_AlgoParse_NoLLMForXLSX_SingleOCRForImage(t *testing.T) {
	t.Run("xlsx_zero_llm_calls", func(t *testing.T) {
		f := excelize.NewFile()
		_ = f.SetCellValue("Sheet1", "A1", "Счет на оплату № 42 от 20.07.2026")
		_ = f.SetCellValue("Sheet1", "A2", "Поставщик: ООО Альфа ИНН 7707083893")
		_ = f.SetCellValue("Sheet1", "A3", "Покупатель: ООО Бета ИНН 500100732259")
		_ = f.SetCellValue("Sheet1", "A4", "№")
		_ = f.SetCellValue("Sheet1", "B4", "Наименование")
		_ = f.SetCellValue("Sheet1", "C4", "Ед.")
		_ = f.SetCellValue("Sheet1", "D4", "Кол-во")
		_ = f.SetCellValue("Sheet1", "E4", "Цена")
		_ = f.SetCellValue("Sheet1", "F4", "Сумма")
		_ = f.SetCellValue("Sheet1", "A5", "1")
		_ = f.SetCellValue("Sheet1", "B5", "Сервер 1U")
		_ = f.SetCellValue("Sheet1", "C5", "шт")
		_ = f.SetCellValue("Sheet1", "D5", "2")
		_ = f.SetCellValue("Sheet1", "E5", "15000.00")
		_ = f.SetCellValue("Sheet1", "F5", "30000.00")
		buf, err := f.WriteToBuffer()
		require.NoError(t, err)
		_ = f.Close()

		// client == nil: для XLSX с AlgoParse нейросеть не нужна вовсе.
		rec := NewRecognizer(nil, Options{AlgoParse: true})
		doc, err := rec.RecognizeBytes(context.Background(), "schet.xlsx", buf.Bytes())
		require.NoError(t, err)
		require.Equal(t, ModeAlgo, doc.Quality.Mode)
		require.Equal(t, "42", doc.Header.Number)
		require.Equal(t, "2026-07-20", doc.Header.Date)
		require.Len(t, doc.Items, 1)
		require.Equal(t, "Сервер 1U", doc.Items[0].Name)
		require.Equal(t, "30000", doc.Header.Totals.TotalWithVAT.String())

		xlsxOut, err := ExportExcel(&BatchResult{Documents: []*Document{doc}})
		require.NoError(t, err)
		require.NotEmpty(t, xlsxOut)
		outFile, err := excelize.OpenReader(bytes.NewReader(xlsxOut))
		require.NoError(t, err)
		_ = outFile.Close()
	})

	t.Run("image_single_ocr_call_only", func(t *testing.T) {
		calls := 0
		mock := &mockLLM{
			fn: func(_ context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error) {
				calls++
				require.Equal(t, llm.TaskDocuments, task)
				require.False(t, req.JSON)
				return llm.ChatResponse{
					Model: "glm-ocr",
					Text: `Акт № 7 от 01.08.2026
Исполнитель: ООО Ромашка ИНН 7707083893
Заказчик: ООО Лютик ИНН 500100732259
| № | Наименование | Ед. | Кол-во | Цена | Сумма |
| 1 | Консультация | час | 3 | 2000.00 | 6000.00 |
Итого к оплате: 6000.00`,
				}, nil
			},
		}

		rec := NewRecognizer(mock, Options{AlgoParse: true})
		doc, err := rec.RecognizeBytes(context.Background(), "act.png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
		require.NoError(t, err)
		require.Equal(t, 1, calls, "должен быть ровно 1 вызов OCR без 2-й нейросети")
		require.Equal(t, ModeOCRAlgo, doc.Quality.Mode)
		require.Equal(t, "glm-ocr + algo", doc.Quality.Model)
		require.Equal(t, DocTypeAct, doc.Header.DocType)
		require.Equal(t, "7", doc.Header.Number)
		require.Len(t, doc.Items, 1)
		require.Equal(t, "6000", doc.Header.Totals.TotalWithVAT.String())
		require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
	})
}

func TestParseDocumentText_PlainTextInvoiceWithApostropheNumbers(t *testing.T) {
	raw := `ЗАО "Милана"
129366, Москва, Ракетный бульвар, 17
Образец заполнения платежного поручения
ИНН 7717027908 КПП 671010011
Сч.№ 40702810500005042124
Получатель ЗАО "Милана"
Банк получателя БИК 044585272
АКБ "Нефтепромбанк" г.Москва Сч.№ 30101810800000000272

СЧЕТ № 000289 от 12 июня 2007 г.

Плательщик: ООО "Чемпион", ИНН 500100732259/671001001, г. Смоленск, ул. 25 Сентября, 12

№ Наименование товара Единица Количество Цена Сумма
1 Монитор 17" Samsung 710N (SKN) TFT шт. 5 5'465.24 27'326.20
2 Принтер HP LaserJet 1020 Q5911A A4, 600x600dpi, 14ppm, USB шт. 2 4'085.12 8'170.24
3 Сканер Bear Paw 2448 TA Pro (A4, 1200x2400, 48bit, USB, Slide) шт. 1 2'019.74 2'019.74

Итого: 37'516.18
В том числе НДС (18%): 5'722.81
Всего к оплате: 37'516.18`

	doc := ParseDocumentText("schet.jpg", raw)
	VerifyAgainstText(doc, raw)

	require.Equal(t, DocTypeInvoice, doc.Header.DocType)
	require.Equal(t, "000289", doc.Header.Number)
	require.Equal(t, "2007-06-12", doc.Header.Date)
	require.Equal(t, `ЗАО "Милана"`, doc.Header.Seller.Name)
	require.Equal(t, "7717027908", doc.Header.Seller.INN)
	require.Equal(t, "671010011", doc.Header.Seller.KPP)
	require.Equal(t, "044585272", doc.Header.Seller.BIK)
	require.Equal(t, "40702810500005042124", doc.Header.Seller.Account)
	require.Equal(t, `ООО "Чемпион"`, doc.Header.Buyer.Name)
	require.Equal(t, "500100732259", doc.Header.Buyer.INN)
	require.Equal(t, "671001001", doc.Header.Buyer.KPP)

	require.Len(t, doc.Items, 3)
	require.Equal(t, `Монитор 17" Samsung 710N (SKN) TFT`, doc.Items[0].Name)
	require.Equal(t, "шт", doc.Items[0].Unit)
	require.Equal(t, "5", doc.Items[0].Quantity.String())
	require.Equal(t, "5465.24", doc.Items[0].Price.String())
	require.Equal(t, "27326.2", doc.Items[0].AmountWithVAT.String())

	require.Equal(t, "37516.18", doc.Header.Totals.TotalWithVAT.StringFixed(2))
	require.Equal(t, "5722.81", doc.Header.Totals.VATAmount.StringFixed(2))
	require.Equal(t, "31793.37", doc.Header.Totals.AmountWithoutVAT.StringFixed(2))
	require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
}

func TestParseDocumentText_OCRTyposConsigneeNotSeller(t *testing.T) {
	raw := `ЗАО "Милана"
ИНН 7717027908 КПП 671010011
Сч.№ 40702810500005042124
Популятель
ЗАО "Милана"
Банк популятеля БИК 044585272
СЧЕТ № 000289 от 12 июня 2007 г.
Платеншик: ООО "Чемпilon", ИНН 500100732259/671001001
Грузопополучатель: ООО "Чемпilon", ИНН 500100732259/671001001`

	doc := ParseDocumentText("invoice.gif", raw)
	require.Equal(t, `ЗАО "Милана"`, doc.Header.Seller.Name)
	require.Equal(t, "7717027908", doc.Header.Seller.INN)
	require.Equal(t, `ООО "Чемпilon"`, doc.Header.Buyer.Name)
	require.Equal(t, "500100732259", doc.Header.Buyer.INN)
}

func TestFixCyrillicHomoglyphs(t *testing.T) {
	// Латинские гомоглифы ('A', 'O', 'a') внутри кириллических слов заменяются на кириллицу.
	require.Equal(t, `ЗАО "Милана"`, fixCyrillicHomoglyphs(`ЗAO "Милaна"`))
	// Чисто латинские названия брендов не трогаются.
	require.Equal(t, `ООО "Альфа" Samsung HP`, fixCyrillicHomoglyphs(`ООО "Aльфа" Samsung HP`))
}

func TestNormalizeVisionImage_UpscaleSmallAndDownscaleLarge(t *testing.T) {
	makePNG := func(w, h int) []byte {
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				img.SetRGBA(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
			}
		}
		var buf bytes.Buffer
		require.NoError(t, png.Encode(&buf, img))
		return buf.Bytes()
	}

	// Мелкий скан 600x800 → мягко увеличивается до длинной стороны 1200px.
	mimeSmall, outSmall := normalizeVisionImage("image/png", makePNG(600, 800))
	require.Equal(t, "image/png", mimeSmall)
	decSmall, _, err := image.Decode(bytes.NewReader(outSmall))
	require.NoError(t, err)
	require.Equal(t, 1200, decSmall.Bounds().Dy())
	require.Equal(t, 900, decSmall.Bounds().Dx())

	// Крупный скан 2400x3600 → уменьшается до длинной стороны 1800px через area-averaging.
	mimeLarge, outLarge := normalizeVisionImage("image/png", makePNG(2400, 3600))
	require.Equal(t, "image/png", mimeLarge)
	decLarge, _, err := image.Decode(bytes.NewReader(outLarge))
	require.NoError(t, err)
	require.Equal(t, 1800, decLarge.Bounds().Dy())
	require.Equal(t, 1200, decLarge.Bounds().Dx())
}

func TestRecognizer_AlgoParse_TableRecognitionFallback(t *testing.T) {
	calls := 0
	mock := &mockLLM{
		fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
			calls++
			if calls == 1 {
				// Первый проход: реквизиты есть, но таблица рассыпалась.
				return llm.ChatResponse{
					Model: "glm-ocr",
					Text:  "Счет на оплату № 15 от 01.09.2026\nПоставщик: ООО Альфа ИНН 7707083893\nПокупатель: ООО Бета ИНН 500100732259\nИтого: 5000.00",
				}, nil
			}
			// Второй проход ("Table Recognition:") возвращает HTML-таблицу.
			return llm.ChatResponse{
				Model: "glm-ocr",
				Text:  `<table><tr><th>№</th><th>Наименование</th><th>Ед.</th><th>Кол-во</th><th>Цена</th><th>Сумма</th></tr><tr><td>1</td><td>Товар А</td><td>шт</td><td>2</td><td>2500.00</td><td>5000.00</td></tr></table>`,
			}, nil
		},
	}

	rec := NewRecognizer(mock, Options{AlgoParse: true})
	doc, err := rec.RecognizeBytes(context.Background(), "scan.png", []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Len(t, doc.Items, 1)
	require.Equal(t, "Товар А", doc.Items[0].Name)
	require.Equal(t, "5000", doc.Items[0].AmountWithVAT.String())
}

func TestParseDocumentText_TORG12_PDFPlainTextAndGLMOCRTable(t *testing.T) {
	t.Run("pdf_plain_text_torg12", func(t *testing.T) {
		raw := `Унифицированная форма № ТОРГ -12
Коды
Форма по ОКУД 0330212
ООО «Ромашка», ИНН 7701234567, КПП 770101001, 125009, г. Москва, ул. Примерная, д. 1, тел. +7 (495) 000 -00-00, р/с
Грузоотправитель 40702810000000000001 в ПАО «Банк», БИК 044500000, к/с 30101810000000000000 по ОКПО 12345678
Склад № 1, г. Москва, ул. Складская, д. 5
ООО «Вектор», ИНН 7807654321, КПП 780701001, 190000, г. Санкт -Петербург, пр. Образцовый, д. 10, тел. +7 (812) 000 -00-00, р/с
Грузополучатель 40702810000000000002 в АО «Банк -2», БИК 044000000, к/с 30101810000000000001 по ОКПО 87654321
ООО «Ромашка», ИНН 7701234567, КПП 770101001, 125009, г. Москва, ул. Примерная, д. 1, тел. +7 (495) 000 -00-00, р/с
Поставщик 40702810000000000001 в ПАО «Банк», БИК 044500000, к/с 30101810000000000000 по ОКПО 12345678
ООО «Вектор», ИНН 7807654321, КПП 780701001, 190000, г. Санкт -Петербург, пр. Образцовый, д. 10, тел. +7 (812) 000 -00-00, р/с
Плательщик 40702810000000000002 в АО «Банк -2», БИК 044000000, к/с 30101810000000000001 по ОКПО 87654321
Основание Договор поставки № 15/2026 от 01.09.2026 номер 15/2026
дата 01.09.2026
Транспортная накладная
номер ТН -245
дата 07.10.2026
Номер документа Дата составления
ТОВАРНАЯ НАКЛАДНАЯ 245 07.10.2026
1 2 3 4 5 6 7 8 9 10 11 12 13 14 15
1
Бумага офисная А4, 80 г/м², 500 л., класс
«С», арт. BP-A4-80 000123 пачка 728 коробка 5 10 125,000 50 350,00 17 500,00 22% 3 850,00 21 350,00
2 Ручка шариковая, синяя, 0,7 мм, арт. PN-101 000245 шт 796 коробка 50 4 2,400 200 25,00 5 000,00 22% 1 100,00 6 100,00
3 Папка-регистратор, 75 мм, ПВХ, арт. FR-75 000310 шт 796 коробка 10 3 19,500 30 180,00 5 400,00 22% 1 188,00 6 588,00
Итого 17 146,900 280 X 27 900,00 X 6 138,00 34 038,00
Всего по накладной 17 146,900 280 X 27 900,00 X 6 138,00 34 038,00`

		doc := ParseDocumentText("torg-12_obrazec.pdf", raw)
		require.Equal(t, DocTypeTORG12, doc.Header.DocType)
		require.Equal(t, "245", doc.Header.Number)
		require.Equal(t, "2026-10-07", doc.Header.Date)
		require.Equal(t, "ООО «Ромашка»", doc.Header.Seller.Name)
		require.Equal(t, "7701234567", doc.Header.Seller.INN)
		require.Equal(t, "770101001", doc.Header.Seller.KPP)
		require.Equal(t, "40702810000000000001", doc.Header.Seller.Account)
		require.Equal(t, "044500000", doc.Header.Seller.BIK)
		require.Equal(t, "ООО «Вектор»", doc.Header.Buyer.Name)
		require.Equal(t, "7807654321", doc.Header.Buyer.INN)
		require.Equal(t, "780701001", doc.Header.Buyer.KPP)
		require.Equal(t, "40702810000000000002", doc.Header.Buyer.Account)
		require.Equal(t, "044000000", doc.Header.Buyer.BIK)

		require.Len(t, doc.Items, 3)
		require.Equal(t, "Бумага офисная А4, 80 г/м², 500 л., класс «С», арт. BP-A4-80", doc.Items[0].Name)
		require.Equal(t, "000123", doc.Items[0].Article)
		require.Equal(t, "пачка", doc.Items[0].Unit)
		require.Equal(t, "50", doc.Items[0].Quantity.String())
		require.Equal(t, "350", doc.Items[0].Price.String())
		require.Equal(t, "17500", doc.Items[0].AmountWithoutVAT.String())
		require.Equal(t, "22%", doc.Items[0].VATRate)
		require.Equal(t, "3850", doc.Items[0].VATAmount.String())
		require.Equal(t, "21350", doc.Items[0].AmountWithVAT.String())

		require.Equal(t, "27900.00", doc.Header.Totals.AmountWithoutVAT.StringFixed(2))
		require.Equal(t, "6138.00", doc.Header.Totals.VATAmount.StringFixed(2))
		require.Equal(t, "34038.00", doc.Header.Totals.TotalWithVAT.StringFixed(2))
	})

	t.Run("glm_ocr_text_only_fast_mode_torg12", func(t *testing.T) {
		raw := `Поставщик
ООО "Компания", ИНН 7700000001, КПП 770000001, БИК 044000001
Плательщик
ООО "Покупатель", ИНН 7700000002, КПП 770000002, БИК 044000001
код
Единица измерения
наименование, код по ОКЕП
Цена, руб. коп.
Сумма без учета НДС, руб. коп.
НДС
ставка, %
сумма, руб. коп.

1 Сетевой коммулятор 8-портовый
- шт 796 - - - - 2 1694.92 3389.83 18% 610.17 4000.00

2 Сетевой коммулятор 16-портовый
- шт 796 - - - - 1 4406.78 4406.78 18% 793.22 5200.00

3 Точка доступа Wi-Fi
- шт 796 - - - - 5 3305.08 16525.42 18% 2974.58 19500.00

Всего по накладной
- шт - - - - 8 X 24322.03 X 4377.97 28700.00`

		doc := ParseDocumentText("blank-torg12-03.png", raw)
		require.Len(t, doc.Items, 3)
		require.Equal(t, "Сетевой коммулятор 8-портовый", doc.Items[0].Name)
		require.Equal(t, "", doc.Items[0].Article)
		require.Equal(t, "шт", doc.Items[0].Unit)
		require.Equal(t, "2", doc.Items[0].Quantity.String())
		require.Equal(t, "4000.00", doc.Items[0].AmountWithVAT.StringFixed(2))
		require.Equal(t, "24322.03", doc.Header.Totals.AmountWithoutVAT.StringFixed(2))
		require.Equal(t, "4377.97", doc.Header.Totals.VATAmount.StringFixed(2))
		require.Equal(t, "28700.00", doc.Header.Totals.TotalWithVAT.StringFixed(2))
	})

	t.Run("glm_ocr_html_torg12_missing_last_th", func(t *testing.T) {
		raw := `Поставщик
ООО "Компания", ИНН 7700000001, КПП 770000001, БИК 044000001
Плательщик
ООО "Покупатель", ИНН 7700000002, КПП 770000002, БИК 044000001
Основание Счет
(договор, заказ-нарда)
<table><thead><tr>
<th>No-мер по порду</th><th>наименование, характерства, сорт, артикул товара</th><th>код</th>
<th>Единица измерения</th><th>Вид упаковки</th><th>Количество в одной месте</th>
<th>мест, штук</th><th>Масса брутто</th><th>Количество (масса нетто)</th>
<th>Цена, руб. коп.</th><th>Сумма без учета НДС, руб. коп.</th><th>НДС ставка,%</th><th>сумма, руб. коп.</th>
</tr></thead><tbody>
<tr><td>1</td><td>Сетевой коммутатор 8-портовый</td><td>-</td><td>шт</td><td>796</td><td>-</td><td>-</td><td>-</td><td>2</td><td>1694.92</td><td>3389.83</td><td>18%</td><td>610.17</td><td>4000.00</td></tr>
<tr><td>2</td><td>Сетевой коммутатор 16-портовый</td><td>-</td><td>шт</td><td>796</td><td>-</td><td>-</td><td>-</td><td>1</td><td>4406.78</td><td>4406.78</td><td>18%</td><td>793.22</td><td>5200.00</td></tr>
<tr><td>3</td><td>Точка доступа Wi-Fi</td><td>-</td><td>шт</td><td>796</td><td>-</td><td>-</td><td>-</td><td>5</td><td>3305.08</td><td>16525.42</td><td>18%</td><td>2974.58</td><td>19500.00</td></tr>
</tbody></table>`

		doc := ParseDocumentText("blank-torg12-03.png", raw)
		require.Empty(t, doc.Header.Contract)
		require.Len(t, doc.Items, 3)
		require.Equal(t, "2", doc.Items[0].Quantity.String())
		require.Equal(t, "3389.83", doc.Items[0].AmountWithoutVAT.StringFixed(2))
		require.Equal(t, "610.17", doc.Items[0].VATAmount.StringFixed(2))
		require.Equal(t, "4000.00", doc.Items[0].AmountWithVAT.StringFixed(2))
		require.Equal(t, "24322.03", doc.Header.Totals.AmountWithoutVAT.StringFixed(2))
		require.Equal(t, "4377.97", doc.Header.Totals.VATAmount.StringFixed(2))
		require.Equal(t, "28700.00", doc.Header.Totals.TotalWithVAT.StringFixed(2))
	})
}

func TestRecognizer_AlgoParse_HeaderCropRecoveryOnScan(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 1200, 800))
	for y := 0; y < 800; y++ {
		for x := 0; x < 1200; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	require.NoError(t, png.Encode(&pngBuf, img))

	calls := 0
	mock := &mockLLM{
		fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
			calls++
			switch calls {
			case 1:
				return llm.ChatResponse{
					Model: "glm-ocr",
					Text: `Поставщик ООО "Компания", ИНН 7707083893
Покупатель ООО "Покупатель", ИНН 500100732259
ТОВАРНАЯ НАКЛАДНАЯ
| № | Наименование | Ед. | Кол-во | Цена | Сумма с НДС |
| 1 | Коммутатор | шт | 2 | 1000.00 | 2000.00 |
Итого: 2000.00`,
				}, nil
			default:
				return llm.ChatResponse{
					Model: "glm-ocr",
					Text: `Номер документа Дата составления
3-0517-2 17 мая 2014`,
				}, nil
			}
		},
	}

	rec := NewRecognizer(mock, Options{AlgoParse: true, VerifyWithOCR: true})
	doc, err := rec.RecognizeBytes(context.Background(), "scan.png", pngBuf.Bytes())
	require.NoError(t, err)
	require.Equal(t, 2, calls)
	require.Equal(t, "3-0517-2", doc.Header.Number)
	require.Equal(t, "2014-05-17", doc.Header.Date)
	require.NotNil(t, doc.Quality.Verify)
	require.True(t, doc.Quality.Verify.Improved)
	require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
}

func TestParseDocumentText_TORG12_GLMOCRColspan15Cols(t *testing.T) {
	raw := `<table><thead>
<tr><th rowspan="2">Номер по порядку</th><th colspan="4">Товар</th><th colspan="3">Количество</th><th rowspan="2">Масса брутто</th><th rowspan="2">Количество (масса нетто)</th><th rowspan="2">Цена, руб. коп.</th><th rowspan="2">Сумма без учета НДС, руб. коп.</th><th colspan="2">НДС</th></tr>
<tr><th>наименование, характеристика, сорт, артикул товара</th><th>код</th><th>наименование</th><th>код по ОКЕИ</th><th>Вид упаковки</th><th>в одном месте</th><th>мест, штук</th><th>Масса брутто</th><th>Количество (масса нетто)</th><th>Цена, руб. коп.</th><th>Сумма без учета НДС, руб. коп.</th><th>Сумма с учетом НДС, руб. коп.</th></tr>
</thead><tbody>
<tr><td>1</td><td>Бумага офисная А4</td><td>000123</td><td>пачка</td><td>728</td><td>коробка</td><td>5</td><td>10</td><td>125,000</td><td>50</td><td>350,00</td><td>17 500,00</td><td>22%</td><td>3 850,00</td><td>21 350,00</td></tr>
</tbody></table>`

	doc := ParseDocumentText("scan.pdf", raw)
	require.Len(t, doc.Items, 1)
	require.Equal(t, "50", doc.Items[0].Quantity.String())
	require.Equal(t, "350", doc.Items[0].Price.String())
	require.Equal(t, "17500", doc.Items[0].AmountWithoutVAT.String())
	require.Equal(t, "22%", doc.Items[0].VATRate)
	require.Equal(t, "3850", doc.Items[0].VATAmount.String())
	require.Equal(t, "21350", doc.Items[0].AmountWithVAT.String())
}

func TestRecognizer_OCRQualityModes(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 1200, 800))
	for y := 0; y < 800; y++ {
		for x := 0; x < 1200; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
	var pngBuf bytes.Buffer
	require.NoError(t, png.Encode(&pngBuf, img))

	t.Run("fast_single_pass_no_extra_calls", func(t *testing.T) {
		calls := 0
		mock := &mockLLM{
			fn: func(_ context.Context, _ string, _ llm.ChatRequest) (llm.ChatResponse, error) {
				calls++
				return llm.ChatResponse{
					Model: "glm-ocr",
					Text:  "Поставщик ООО \"Компания\" ИНН 7707083893\nПокупатель ООО \"Покупатель\" ИНН 500100732259",
				}, nil
			},
		}
		rec := NewRecognizer(mock, Options{AlgoParse: true, VerifyWithOCR: true, OCRQuality: OCRQualityFast})
		_, err := rec.RecognizeBytes(context.Background(), "scan.png", pngBuf.Bytes())
		require.NoError(t, err)
		require.Equal(t, 1, calls)
	})

	t.Run("slow_always_runs_table_and_recovers_top_inn", func(t *testing.T) {
		calls := 0
		mock := &mockLLM{
			fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
				calls++
				switch calls {
				case 1:
					return llm.ChatResponse{
						Model: "glm-ocr",
						Text:  "Поставщик ООО \"Компания\"\nПокупатель ООО \"Покупатель\"\n| № | Наименование | Ед. | Кол-во | Цена | Сумма |\n| 1 | Товар | шт | 1 | 100.00 | 100.00 |",
					}, nil
				case 2:
					// Table Recognition даёт более полную строку с НДС.
					return llm.ChatResponse{
						Model: "glm-ocr",
						Text:  "<table><tr><th>№</th><th>Наименование</th><th>Ед.</th><th>Кол-во</th><th>Цена</th><th>Сумма без НДС</th><th>Сумма НДС</th><th>Сумма с НДС</th></tr><tr><td>1</td><td>Товар</td><td>шт</td><td>1</td><td>100.00</td><td>100.00</td><td>20.00</td><td>120.00</td></tr></table>",
					}, nil
				case 3:
					// Middle header crop: добирает номер и дату.
					return llm.ChatResponse{
						Model: "glm-ocr",
						Text:  "Номер документа Дата составления\n3-0517-2 17 мая 2014",
					}, nil
				default:
					// Top header crop: добирает ИНН.
					return llm.ChatResponse{
						Model: "glm-ocr",
						Text:  "Поставщик ООО \"Компания\", ИНН 7707083893\nПокупатель ООО \"Покупатель\", ИНН 500100732259",
					}, nil
				}
			},
		}
		rec := NewRecognizer(mock, Options{AlgoParse: true, VerifyWithOCR: true, OCRQuality: OCRQualitySlow})
		doc, err := rec.RecognizeBytes(context.Background(), "scan.png", pngBuf.Bytes())
		require.NoError(t, err)
		require.Equal(t, 4, calls)
		require.Equal(t, "3-0517-2", doc.Header.Number)
		require.Equal(t, "2014-05-17", doc.Header.Date)
		require.Equal(t, "7707083893", doc.Header.Seller.INN)
		require.Equal(t, "500100732259", doc.Header.Buyer.INN)
		require.Equal(t, "120", doc.Items[0].AmountWithVAT.String())
	})
}

func TestAlgoParser_FieldOrigins_ParsedComputedAndMissing(t *testing.T) {
	t.Run("computed_totals_and_excel_marker", func(t *testing.T) {
		raw := `Счет на оплату № 88 от 05.09.2026
Поставщик: ООО Альфа, ИНН 7707083893
Покупатель: ООО Бета, ИНН 500100732259
| № | Наименование | Ед. | Кол-во | Цена | Сумма |
| 1 | Сервер | шт | 2 | 15000.00 | 30000.00 |`

		doc := ParseDocumentText("no_totals.txt", raw)
		Validate(doc)

		require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
		require.Len(t, doc.Items, 1)
		require.Equal(t, OriginParsed, doc.Items[0].Origin(FieldQuantity))
		require.Equal(t, OriginParsed, doc.Items[0].Origin(FieldPrice))
		require.Equal(t, OriginParsed, doc.Items[0].Origin(FieldAmountWithVAT))
		require.Equal(t, OriginComputed, doc.Items[0].Origin(FieldAmountWithoutVAT))

		require.Equal(t, "30000", doc.Header.Totals.TotalWithVAT.String())
		require.Equal(t, OriginComputed, doc.Header.Totals.Origin(FieldTotalWithVAT))
		require.Equal(t, OriginComputed, doc.Header.Totals.Origin(FieldAmountWithoutVAT))
		require.Equal(t, OriginMissing, doc.Header.Totals.Origin(FieldVATAmount))

		xlsxBytes, err := ExportDocumentExcel(doc)
		require.NoError(t, err)
		f, err := excelize.OpenReader(bytes.NewReader(xlsxBytes))
		require.NoError(t, err)
		defer func() { _ = f.Close() }()

		regNote, err := f.GetCellValue(sheetRegistry, "T2")
		require.NoError(t, err)
		require.Contains(t, regNote, "Вычислено")
	})

	t.Run("missing_table_numbers_trigger_needs_review", func(t *testing.T) {
		raw := `УПД № 99 от 06.09.2026
Продавец: ООО Альфа, ИНН 7707083893
Покупатель: ООО Бета, ИНН 500100732259
| № | Наименование | Ед. | Кол-во | Цена | Сумма |
| 1 | Деталь | шт | — | - | 1000.00 |`

		doc := ParseDocumentText("incomplete.txt", raw)
		Validate(doc)

		require.Equal(t, StatusWarnings, doc.ValidationStatus)
		require.Equal(t, OriginMissing, doc.Items[0].Origin(FieldQuantity))
		require.Equal(t, OriginMissing, doc.Items[0].Origin(FieldPrice))
		require.Equal(t, OriginParsed, doc.Items[0].Origin(FieldAmountWithVAT))

		var hasQtyWarn, hasPriceWarn bool
		for _, w := range doc.Warnings {
			if w.Code == "MISSING_REQUIRED_NUMBER" && w.Field == "items[0].quantity" {
				hasQtyWarn = true
			}
			if w.Code == "MISSING_REQUIRED_NUMBER" && w.Field == "items[0].price" {
				hasPriceWarn = true
			}
		}
		require.True(t, hasQtyWarn)
		require.True(t, hasPriceWarn)
	})

	t.Run("explicit_zero_vs_dash_in_table", func(t *testing.T) {
		raw := `УПД № 101 от 07.09.2026
Продавец: ООО Альфа, ИНН 7707083893
Покупатель: ООО Бета, ИНН 500100732259
<table>
<tr><th>№</th><th>Наименование</th><th>Ед.</th><th>Кол-во</th><th>Цена</th><th>Сумма без НДС</th><th>Сумма НДС</th><th>Сумма с НДС</th></tr>
<tr><td>1</td><td>Товар с нулевым НДС</td><td>шт</td><td>1</td><td>1000.00</td><td>1000.00</td><td>0.00</td><td>1000.00</td></tr>
<tr><td>2</td><td>Товар с прочерком НДС</td><td>шт</td><td>1</td><td>500.00</td><td>500.00</td><td>—</td><td>500.00</td></tr>
</table>
Итого: 1500.00`

		doc := ParseDocumentText("zero_vs_dash.html", raw)
		Validate(doc)

		require.Equal(t, StatusOK, doc.ValidationStatus, "warnings: %+v", doc.Warnings)
		require.Len(t, doc.Items, 2)
		require.True(t, doc.Items[0].VATAmount.IsZero())
		require.Equal(t, OriginParsed, doc.Items[0].Origin(FieldVATAmount))
		require.True(t, doc.Items[1].VATAmount.IsZero())
		require.Equal(t, OriginMissing, doc.Items[1].Origin(FieldVATAmount))
		require.False(t, strings.Contains(doc.Items[0].Name, "—"))
	})
}
