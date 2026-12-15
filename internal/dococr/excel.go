package dococr

import (
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shopspring/decimal"
	"github.com/xuri/excelize/v2"
)

const (
	sheetRegistry = "Реестр документов"
	sheetHeaders  = "Реквизиты и шапка"
	sheetItems    = "Позиции"
	sheetWarnings = "Ошибки и сверка"
)

// ExportDocumentExcel экспортирует один распознанный документ в .xlsx.
func ExportDocumentExcel(doc *Document) ([]byte, error) {
	if doc == nil {
		return nil, fmt.Errorf("dococr: документ пуст")
	}
	return ExportExcel(&BatchResult{Documents: []*Document{doc}})
}

// ExportExcel экспортирует пакет распознанных документов в структурированный .xlsx.
func ExportExcel(res *BatchResult) ([]byte, error) {
	f, err := buildWorkbook(res)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	buf, err := f.WriteToBuffer()
	if err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WriteExcel записывает .xlsx в поток w.
func WriteExcel(w io.Writer, res *BatchResult) error {
	f, err := buildWorkbook(res)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	return f.Write(w)
}

type excelStyles struct {
	header        int
	text          int
	textCode      int
	textErr       int
	textWarn      int
	date          int
	dateErr       int
	money         int
	moneyErr      int
	moneyWarn     int
	moneyComputed int
	qty           int
	qtyErr        int
	qtyWarn       int
	qtyComputed   int
	missing       int
	missingErr    int
	intCell       int
	totalLabel    int
	totalMoney    int
	totalInt      int
	statusOK      int
	statusWarn    int
	statusErr     int
	rowErr        int
	rowWarn       int
}

func newExcelStyles(f *excelize.File) excelStyles {
	moneyFmt := "0.00"
	qtyFmt := "General"
	dateFmt := "dd.mm.yyyy"
	textFmt := "@"

	thinBorders := []excelize.Border{
		{Type: "left", Color: "CBD5E1", Style: 1},
		{Type: "right", Color: "CBD5E1", Style: 1},
		{Type: "top", Color: "CBD5E1", Style: 1},
		{Type: "bottom", Color: "CBD5E1", Style: 1},
	}

	errFill := excelize.Fill{Type: "pattern", Color: []string{"FDE8E8"}, Pattern: 1}
	warnFill := excelize.Fill{Type: "pattern", Color: []string{"FEF3C7"}, Pattern: 1}
	computedFill := excelize.Fill{Type: "pattern", Color: []string{"EFF6FF"}, Pattern: 1}
	okFill := excelize.Fill{Type: "pattern", Color: []string{"DCFCE7"}, Pattern: 1}
	totalFill := excelize.Fill{Type: "pattern", Color: []string{"F1F5F9"}, Pattern: 1}

	mk := func(st *excelize.Style) int {
		id, _ := f.NewStyle(st)
		return id
	}

	return excelStyles{
		header: mk(&excelize.Style{
			Fill:      excelize.Fill{Type: "pattern", Color: []string{"E2E8F0"}, Pattern: 1},
			Font:      &excelize.Font{Bold: true, Color: "0F172A"},
			Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "center", WrapText: true},
			Border:    thinBorders,
		}),
		text: mk(&excelize.Style{
			Alignment: &excelize.Alignment{Vertical: "top", WrapText: true},
			Border:    thinBorders,
		}),
		textCode: mk(&excelize.Style{
			CustomNumFmt: &textFmt,
			Alignment:    &excelize.Alignment{Vertical: "top"},
			Border:       thinBorders,
		}),
		textErr: mk(&excelize.Style{
			CustomNumFmt: &textFmt,
			Fill:         errFill,
			Font:         &excelize.Font{Color: "991B1B"},
			Alignment:    &excelize.Alignment{Vertical: "top", WrapText: true},
			Border:       thinBorders,
		}),
		textWarn: mk(&excelize.Style{
			CustomNumFmt: &textFmt,
			Fill:         warnFill,
			Font:         &excelize.Font{Color: "92400E"},
			Alignment:    &excelize.Alignment{Vertical: "top", WrapText: true},
			Border:       thinBorders,
		}),
		date: mk(&excelize.Style{
			CustomNumFmt: &dateFmt,
			Alignment:    &excelize.Alignment{Horizontal: "center", Vertical: "top"},
			Border:       thinBorders,
		}),
		dateErr: mk(&excelize.Style{
			CustomNumFmt: &dateFmt,
			Fill:         errFill,
			Font:         &excelize.Font{Color: "991B1B"},
			Alignment:    &excelize.Alignment{Horizontal: "center", Vertical: "top"},
			Border:       thinBorders,
		}),
		money: mk(&excelize.Style{
			CustomNumFmt: &moneyFmt,
			Alignment:    &excelize.Alignment{Horizontal: "right", Vertical: "top"},
			Border:       thinBorders,
		}),
		moneyErr: mk(&excelize.Style{
			CustomNumFmt: &moneyFmt,
			Fill:         errFill,
			Font:         &excelize.Font{Color: "991B1B", Bold: true},
			Alignment:    &excelize.Alignment{Horizontal: "right", Vertical: "top"},
			Border:       thinBorders,
		}),
		moneyWarn: mk(&excelize.Style{
			CustomNumFmt: &moneyFmt,
			Fill:         warnFill,
			Font:         &excelize.Font{Color: "92400E"},
			Alignment:    &excelize.Alignment{Horizontal: "right", Vertical: "top"},
			Border:       thinBorders,
		}),
		moneyComputed: mk(&excelize.Style{
			CustomNumFmt: &moneyFmt,
			Fill:         computedFill,
			Font:         &excelize.Font{Color: "1D4ED8", Italic: true},
			Alignment:    &excelize.Alignment{Horizontal: "right", Vertical: "top"},
			Border:       thinBorders,
		}),
		qty: mk(&excelize.Style{
			CustomNumFmt: &qtyFmt,
			Alignment:    &excelize.Alignment{Horizontal: "right", Vertical: "top"},
			Border:       thinBorders,
		}),
		qtyErr: mk(&excelize.Style{
			CustomNumFmt: &qtyFmt,
			Fill:         errFill,
			Font:         &excelize.Font{Color: "991B1B"},
			Alignment:    &excelize.Alignment{Horizontal: "right", Vertical: "top"},
			Border:       thinBorders,
		}),
		qtyWarn: mk(&excelize.Style{
			CustomNumFmt: &qtyFmt,
			Fill:         warnFill,
			Font:         &excelize.Font{Color: "92400E"},
			Alignment:    &excelize.Alignment{Horizontal: "right", Vertical: "top"},
			Border:       thinBorders,
		}),
		qtyComputed: mk(&excelize.Style{
			CustomNumFmt: &qtyFmt,
			Fill:         computedFill,
			Font:         &excelize.Font{Color: "1D4ED8", Italic: true},
			Alignment:    &excelize.Alignment{Horizontal: "right", Vertical: "top"},
			Border:       thinBorders,
		}),
		missing: mk(&excelize.Style{
			CustomNumFmt: &textFmt,
			Fill:         warnFill,
			Font:         &excelize.Font{Color: "92400E", Italic: true},
			Alignment:    &excelize.Alignment{Horizontal: "center", Vertical: "top"},
			Border:       thinBorders,
		}),
		missingErr: mk(&excelize.Style{
			CustomNumFmt: &textFmt,
			Fill:         errFill,
			Font:         &excelize.Font{Color: "991B1B", Bold: true},
			Alignment:    &excelize.Alignment{Horizontal: "center", Vertical: "top"},
			Border:       thinBorders,
		}),
		intCell: mk(&excelize.Style{
			Alignment: &excelize.Alignment{Horizontal: "right", Vertical: "top"},
			Border:    thinBorders,
		}),
		totalLabel: mk(&excelize.Style{
			Fill:      totalFill,
			Font:      &excelize.Font{Bold: true},
			Alignment: &excelize.Alignment{Horizontal: "right", Vertical: "center"},
			Border:    thinBorders,
		}),
		totalMoney: mk(&excelize.Style{
			CustomNumFmt: &moneyFmt,
			Fill:         totalFill,
			Font:         &excelize.Font{Bold: true},
			Alignment:    &excelize.Alignment{Horizontal: "right", Vertical: "center"},
			Border:       thinBorders,
		}),
		totalInt: mk(&excelize.Style{
			Fill:      totalFill,
			Font:      &excelize.Font{Bold: true},
			Alignment: &excelize.Alignment{Horizontal: "right", Vertical: "center"},
			Border:    thinBorders,
		}),
		statusOK: mk(&excelize.Style{
			Fill:      okFill,
			Font:      &excelize.Font{Bold: true, Color: "166534"},
			Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "top"},
			Border:    thinBorders,
		}),
		statusWarn: mk(&excelize.Style{
			Fill:      warnFill,
			Font:      &excelize.Font{Bold: true, Color: "92400E"},
			Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "top"},
			Border:    thinBorders,
		}),
		statusErr: mk(&excelize.Style{
			Fill:      errFill,
			Font:      &excelize.Font{Bold: true, Color: "991B1B"},
			Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "top"},
			Border:    thinBorders,
		}),
		rowErr: mk(&excelize.Style{
			Fill:      errFill,
			Font:      &excelize.Font{Color: "991B1B"},
			Alignment: &excelize.Alignment{Vertical: "top", WrapText: true},
			Border:    thinBorders,
		}),
		rowWarn: mk(&excelize.Style{
			Fill:      warnFill,
			Font:      &excelize.Font{Color: "92400E"},
			Alignment: &excelize.Alignment{Vertical: "top", WrapText: true},
			Border:    thinBorders,
		}),
	}
}

type sheetWriter struct {
	f      *excelize.File
	name   string
	widths []int
	err    error
}

func newSheetWriter(f *excelize.File, name string, headers []string, headerStyle int) *sheetWriter {
	sw := &sheetWriter{
		f:      f,
		name:   name,
		widths: make([]int, len(headers)),
	}
	for i, h := range headers {
		sw.widths[i] = utf8.RuneCountInString(h)
		sw.setCell(i+1, 1, h, headerStyle)
	}
	sw.setRowHeight(1, 24)
	sw.freezeTopRow()
	return sw
}

func (s *sheetWriter) setCell(col, row int, val any, styleID int) {
	if s.err != nil {
		return
	}
	cell, err := excelize.CoordinatesToCellName(col, row)
	if err != nil {
		s.err = err
		return
	}
	if err := s.f.SetCellValue(s.name, cell, val); err != nil {
		s.err = err
		return
	}
	if styleID > 0 {
		if err := s.f.SetCellStyle(s.name, cell, cell, styleID); err != nil {
			s.err = err
			return
		}
	}
	s.trackWidth(col-1, val)
}

func (s *sheetWriter) setFormula(col, row int, formula string, styleID int) {
	if s.err != nil {
		return
	}
	cell, err := excelize.CoordinatesToCellName(col, row)
	if err != nil {
		s.err = err
		return
	}
	if err := s.f.SetCellFormula(s.name, cell, formula); err != nil {
		s.err = err
		return
	}
	if styleID > 0 {
		if err := s.f.SetCellStyle(s.name, cell, cell, styleID); err != nil {
			s.err = err
			return
		}
	}
}

func (s *sheetWriter) setDateOrText(col, row int, isoDate string, dateStyle, textStyle int) {
	if t, err := time.Parse("2006-01-02", strings.TrimSpace(isoDate)); err == nil {
		s.setCell(col, row, t, dateStyle)
		s.trackWidth(col-1, "02.01.2006")
		return
	}
	s.setCell(col, row, isoDate, textStyle)
}

func (s *sheetWriter) setDecimal(col, row int, d decimal.Decimal, styleID int) {
	f := d.InexactFloat64()
	s.setCell(col, row, f, styleID)
	s.trackWidth(col-1, d.StringFixed(2))
}

func (s *sheetWriter) addComment(col, row int, text string) {
	if s.err != nil || strings.TrimSpace(text) == "" {
		return
	}
	cell, err := excelize.CoordinatesToCellName(col, row)
	if err != nil {
		s.err = err
		return
	}
	if err := s.f.AddComment(s.name, excelize.Comment{
		Cell:      cell,
		Author:    "OneBase OCR",
		Paragraph: []excelize.RichTextRun{{Text: text}},
		Width:     220,
		Height:    48,
	}); err != nil {
		s.err = err
	}
}

func (s *sheetWriter) setNumberWithOrigin(
	col, row int,
	d decimal.Decimal,
	origin ValueOrigin,
	fieldLabel string,
	sev WarningSeverity,
	normalStyle, warnStyle, errStyle, computedStyle int,
	st excelStyles,
) {
	if origin == OriginMissing {
		missStyle := st.missing
		if sev == SeverityError {
			missStyle = st.missingErr
		}
		s.setCell(col, row, "Не распознано", missStyle)
		s.addComment(col, row, fmt.Sprintf("Поле «%s» не распознано в документе", fieldLabel))
		return
	}
	styleID := normalStyle
	switch sev {
	case SeverityError:
		styleID = errStyle
	case SeverityWarn:
		styleID = warnStyle
	default:
		if origin == OriginComputed && computedStyle > 0 {
			styleID = computedStyle
		}
	}
	s.setDecimal(col, row, d, styleID)
	if origin == OriginComputed {
		s.addComment(col, row, fmt.Sprintf("Вычислено автоматически (%s)", fieldLabel))
	}
}

func (s *sheetWriter) setRowHeight(row int, h float64) {
	if s.err != nil {
		return
	}
	s.err = s.f.SetRowHeight(s.name, row, h)
}

func (s *sheetWriter) freezeTopRow() {
	if s.err != nil {
		return
	}
	s.err = s.f.SetPanes(s.name, &excelize.Panes{
		Freeze:      true,
		Split:       false,
		YSplit:      1,
		TopLeftCell: "A2",
		ActivePane:  "bottomLeft",
	})
}

func (s *sheetWriter) trackWidth(colIdx int, val any) {
	if colIdx < 0 || colIdx >= len(s.widths) || val == nil {
		return
	}
	var text string
	switch v := val.(type) {
	case time.Time:
		text = "02.01.2006"
	case string:
		text = v
	default:
		text = fmt.Sprintf("%v", v)
	}
	if n := utf8.RuneCountInString(text); n > s.widths[colIdx] {
		s.widths[colIdx] = n
	}
}

func (s *sheetWriter) applyColWidths() {
	if s.err != nil {
		return
	}
	for i, wLen := range s.widths {
		colName, err := excelize.ColumnNumberToName(i + 1)
		if err != nil {
			s.err = err
			return
		}
		w := float64(wLen)*1.15 + 2
		if w < 10 {
			w = 10
		}
		if w > 45 {
			w = 45
		}
		if err := s.f.SetColWidth(s.name, colName, colName, w); err != nil {
			s.err = err
			return
		}
	}
}

func buildWorkbook(res *BatchResult) (*excelize.File, error) {
	if res == nil {
		res = &BatchResult{}
	}

	f := excelize.NewFile()
	if err := f.SetSheetName("Sheet1", sheetRegistry); err != nil {
		_ = f.Close()
		return nil, err
	}
	for _, name := range []string{sheetHeaders, sheetItems, sheetWarnings} {
		if _, err := f.NewSheet(name); err != nil {
			_ = f.Close()
			return nil, err
		}
	}

	st := newExcelStyles(f)

	if err := fillRegistrySheet(f, st, res); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := fillHeadersSheet(f, st, res); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := fillItemsSheet(f, st, res); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := fillWarningsSheet(f, st, res); err != nil {
		_ = f.Close()
		return nil, err
	}

	return f, nil
}

func fillRegistrySheet(f *excelize.File, st excelStyles, res *BatchResult) error {
	cols := []string{
		"№", "Файл", "Режим", "Страниц", "Тип документа", "Номер", "Дата",
		"Продавец", "ИНН продавца", "Покупатель", "ИНН покупателя", "Валюта",
		"Сумма без НДС", "Сумма НДС", "Всего с НДС", "Позиций", "Статус сверки", "Замечаний", "Перепроверка OCR",
		"Примечание по числам",
	}
	sw := newSheetWriter(f, sheetRegistry, cols, st.header)

	for i, doc := range res.Documents {
		row := i + 2
		if doc == nil {
			continue
		}
		sw.setCell(1, row, i+1, st.intCell)
		sw.setCell(2, row, doc.Quality.SourceFile, st.text)
		sw.setCell(3, row, string(doc.Quality.Mode), st.text)
		sw.setCell(4, row, doc.Quality.PageCount, st.intCell)
		sw.setCell(5, row, string(doc.Header.DocType), st.text)
		sw.setCell(6, row, doc.Header.Number, st.textCode)
		sw.setDateOrText(7, row, doc.Header.Date, pickDateStyle(doc, "header.date", st), pickTextStyle(doc, "header.date", st))
		sw.setCell(8, row, doc.Header.Seller.Name, pickTextStyle(doc, "header.seller.name", st))
		sw.setCell(9, row, doc.Header.Seller.INN, pickCodeStyle(doc, "header.seller.inn", st))
		sw.setCell(10, row, doc.Header.Buyer.Name, st.text)
		sw.setCell(11, row, doc.Header.Buyer.INN, pickCodeStyle(doc, "header.buyer.inn", st))
		curVal, curStyle, curComment := pickCurrencyCell(doc, st)
		sw.setCell(12, row, curVal, curStyle)
		sw.addComment(12, row, curComment)
		sw.setNumberWithOrigin(13, row, doc.Header.Totals.AmountWithoutVAT, doc.Header.Totals.Origin(FieldAmountWithoutVAT), "Сумма без НДС", fieldSeverity(doc, "header.totals.amount_without_vat"), st.money, st.moneyWarn, st.moneyErr, st.moneyComputed, st)
		sw.setNumberWithOrigin(14, row, doc.Header.Totals.VATAmount, doc.Header.Totals.Origin(FieldVATAmount), "Сумма НДС", fieldSeverity(doc, "header.totals.vat_amount"), st.money, st.moneyWarn, st.moneyErr, st.moneyComputed, st)
		sw.setNumberWithOrigin(15, row, doc.Header.Totals.TotalWithVAT, doc.Header.Totals.Origin(FieldTotalWithVAT), "Всего с НДС", fieldSeverity(doc, "header.totals.total_with_vat"), st.money, st.moneyWarn, st.moneyErr, st.moneyComputed, st)
		sw.setCell(16, row, len(doc.Items), st.intCell)
		sw.setCell(17, row, statusLabel(doc.ValidationStatus), statusStyle(doc.ValidationStatus, st))
		sw.setCell(18, row, len(doc.Warnings), st.intCell)
		sw.setCell(19, row, verifyLabel(doc.Quality.Verify), st.text)
		sw.setCell(20, row, formatTotalsOriginNote(doc.Header.Totals), st.text)
		sw.setRowHeight(row, 20)
	}

	if len(res.Documents) > 0 {
		totalRow := len(res.Documents) + 2
		lastDataRow := len(res.Documents) + 1
		sw.setCell(12, totalRow, "ИТОГО:", st.totalLabel)
		sw.setFormula(13, totalRow, fmt.Sprintf("SUM(M2:M%d)", lastDataRow), st.totalMoney)
		sw.setFormula(14, totalRow, fmt.Sprintf("SUM(N2:N%d)", lastDataRow), st.totalMoney)
		sw.setFormula(15, totalRow, fmt.Sprintf("SUM(O2:O%d)", lastDataRow), st.totalMoney)
		sw.setFormula(16, totalRow, fmt.Sprintf("SUM(P2:P%d)", lastDataRow), st.totalInt)
		sw.setFormula(18, totalRow, fmt.Sprintf("SUM(R2:R%d)", lastDataRow), st.totalInt)
		sw.setRowHeight(totalRow, 22)
	}

	sw.applyColWidths()
	return sw.err
}

func fillHeadersSheet(f *excelize.File, st excelStyles, res *BatchResult) error {
	cols := []string{
		"Файл", "Тип документа", "Номер", "Дата", "Валюта", "Основание / Договор", "Назначение платежа",
		"Продавец", "ИНН продавца", "КПП продавца", "ОГРН продавца", "БИК продавца", "Счёт продавца",
		"Покупатель", "ИНН покупателя", "КПП покупателя", "ОГРН покупателя", "БИК покупателя", "Счёт покупателя",
		"Сумма без НДС", "Сумма НДС", "Всего с НДС", "Статус сверки", "Примечание по числам",
		"Подразделение", "МОЛ", "Телефон", "Сдал / Выдал", "Документ-основание",
	}
	sw := newSheetWriter(f, sheetHeaders, cols, st.header)

	for i, doc := range res.Documents {
		row := i + 2
		if doc == nil {
			continue
		}
		h := doc.Header
		sw.setCell(1, row, doc.Quality.SourceFile, st.text)
		sw.setCell(2, row, string(h.DocType), st.text)
		sw.setCell(3, row, h.Number, st.textCode)
		sw.setDateOrText(4, row, h.Date, pickDateStyle(doc, "header.date", st), pickTextStyle(doc, "header.date", st))
		curVal, curStyle, curComment := pickCurrencyCell(doc, st)
		sw.setCell(5, row, curVal, curStyle)
		sw.addComment(5, row, curComment)
		sw.setCell(6, row, h.Contract, st.text)
		sw.setCell(7, row, h.PaymentPurpose, st.text)

		sw.setCell(8, row, h.Seller.Name, pickTextStyle(doc, "header.seller.name", st))
		sw.setCell(9, row, h.Seller.INN, pickCodeStyle(doc, "header.seller.inn", st))
		sw.setCell(10, row, h.Seller.KPP, pickCodeStyle(doc, "header.seller.kpp", st))
		sw.setCell(11, row, h.Seller.OGRN, pickCodeStyle(doc, "header.seller.ogrn", st))
		sw.setCell(12, row, h.Seller.BIK, pickCodeStyle(doc, "header.seller.bik", st))
		sw.setCell(13, row, h.Seller.Account, st.textCode)

		sw.setCell(14, row, h.Buyer.Name, st.text)
		sw.setCell(15, row, h.Buyer.INN, pickCodeStyle(doc, "header.buyer.inn", st))
		sw.setCell(16, row, h.Buyer.KPP, pickCodeStyle(doc, "header.buyer.kpp", st))
		sw.setCell(17, row, h.Buyer.OGRN, pickCodeStyle(doc, "header.buyer.ogrn", st))
		sw.setCell(18, row, h.Buyer.BIK, pickCodeStyle(doc, "header.buyer.bik", st))
		sw.setCell(19, row, h.Buyer.Account, st.textCode)

		sw.setNumberWithOrigin(20, row, h.Totals.AmountWithoutVAT, h.Totals.Origin(FieldAmountWithoutVAT), "Сумма без НДС", fieldSeverity(doc, "header.totals.amount_without_vat"), st.money, st.moneyWarn, st.moneyErr, st.moneyComputed, st)
		sw.setNumberWithOrigin(21, row, h.Totals.VATAmount, h.Totals.Origin(FieldVATAmount), "Сумма НДС", fieldSeverity(doc, "header.totals.vat_amount"), st.money, st.moneyWarn, st.moneyErr, st.moneyComputed, st)
		sw.setNumberWithOrigin(22, row, h.Totals.TotalWithVAT, h.Totals.Origin(FieldTotalWithVAT), "Всего с НДС", fieldSeverity(doc, "header.totals.total_with_vat"), st.money, st.moneyWarn, st.moneyErr, st.moneyComputed, st)
		sw.setCell(23, row, statusLabel(doc.ValidationStatus), statusStyle(doc.ValidationStatus, st))
		sw.setCell(24, row, formatTotalsOriginNote(h.Totals), st.text)
		sw.setCell(25, row, h.Department, st.text)
		sw.setCell(26, row, h.MOL, st.text)
		sw.setCell(27, row, h.Phone, st.textCode)
		sw.setCell(28, row, h.IssuedBy, st.text)
		sw.setCell(29, row, h.BaseDocument, st.text)
		sw.setRowHeight(row, 20)
	}

	sw.applyColWidths()
	return sw.err
}

func fillItemsSheet(f *excelize.File, st excelStyles, res *BatchResult) error {
	cols := []string{
		"Файл", "Тип документа", "Номер документа", "Дата", "Продавец", "ИНН продавца",
		"№ стр.", "Наименование", "Артикул / Код", "Ед. изм.",
		"Количество", "Цена", "Ставка НДС", "Сумма без НДС", "Сумма НДС", "Сумма с НДС", "Замечания", "Происхождение чисел",
	}
	sw := newSheetWriter(f, sheetItems, cols, st.header)

	row := 2
	for _, doc := range res.Documents {
		if doc == nil {
			continue
		}
		for itemIdx, it := range doc.Items {
			rowSev := maxSeverity(it.Warnings)
			textSt := st.text
			switch rowSev {
			case SeverityError:
				textSt = st.rowErr
			case SeverityWarn:
				textSt = st.rowWarn
			}

			sw.setCell(1, row, doc.Quality.SourceFile, st.text)
			sw.setCell(2, row, string(doc.Header.DocType), st.text)
			sw.setCell(3, row, doc.Header.Number, st.textCode)
			sw.setDateOrText(4, row, doc.Header.Date, st.date, st.text)
			sw.setCell(5, row, doc.Header.Seller.Name, st.text)
			sw.setCell(6, row, doc.Header.Seller.INN, st.textCode)

			sw.setCell(7, row, it.LineNo, st.intCell)
			sw.setCell(8, row, it.Name, textSt)
			sw.setCell(9, row, it.Article, st.textCode)
			sw.setCell(10, row, it.Unit, st.text)
			sw.setNumberWithOrigin(11, row, it.Quantity, it.Origin(FieldQuantity), "Количество", itemFieldSeverity(it.Warnings, itemIdx, FieldQuantity, rowSev), st.qty, st.qtyWarn, st.qtyErr, st.qtyComputed, st)
			sw.setNumberWithOrigin(12, row, it.Price, it.Origin(FieldPrice), "Цена", itemFieldSeverity(it.Warnings, itemIdx, FieldPrice, rowSev), st.money, st.moneyWarn, st.moneyErr, st.moneyComputed, st)
			sw.setCell(13, row, it.VATRate, st.text)
			sw.setNumberWithOrigin(14, row, it.AmountWithoutVAT, it.Origin(FieldAmountWithoutVAT), "Сумма без НДС", itemFieldSeverity(it.Warnings, itemIdx, FieldAmountWithoutVAT, rowSev), st.money, st.moneyWarn, st.moneyErr, st.moneyComputed, st)
			sw.setNumberWithOrigin(15, row, it.VATAmount, it.Origin(FieldVATAmount), "Сумма НДС", itemFieldSeverity(it.Warnings, itemIdx, FieldVATAmount, rowSev), st.money, st.moneyWarn, st.moneyErr, st.moneyComputed, st)
			sw.setNumberWithOrigin(16, row, it.AmountWithVAT, it.Origin(FieldAmountWithVAT), "Сумма с НДС", itemFieldSeverity(it.Warnings, itemIdx, FieldAmountWithVAT, rowSev), st.money, st.moneyWarn, st.moneyErr, st.moneyComputed, st)
			sw.setCell(17, row, joinWarnings(it.Warnings), textSt)
			sw.setCell(18, row, formatItemOriginNote(it), st.text)
			sw.setRowHeight(row, 20)
			row++
		}
	}

	if row > 2 {
		lastDataRow := row - 1
		sw.setCell(13, row, "ИТОГО:", st.totalLabel)
		sw.setFormula(14, row, fmt.Sprintf("SUM(N2:N%d)", lastDataRow), st.totalMoney)
		sw.setFormula(15, row, fmt.Sprintf("SUM(O2:O%d)", lastDataRow), st.totalMoney)
		sw.setFormula(16, row, fmt.Sprintf("SUM(P2:P%d)", lastDataRow), st.totalMoney)
		sw.setRowHeight(row, 22)
	}

	sw.applyColWidths()
	return sw.err
}

func fillWarningsSheet(f *excelize.File, st excelStyles, res *BatchResult) error {
	cols := []string{
		"Файл", "Тип документа", "Номер", "Уровень", "Код", "Поле", "Строка ТЧ", "Описание",
	}
	sw := newSheetWriter(f, sheetWarnings, cols, st.header)

	row := 2
	for _, fe := range res.Errors {
		sw.setCell(1, row, fe.File, st.rowErr)
		sw.setCell(2, row, "", st.rowErr)
		sw.setCell(3, row, "", st.rowErr)
		sw.setCell(4, row, string(SeverityError), st.rowErr)
		sw.setCell(5, row, "FILE_ERROR", st.rowErr)
		sw.setCell(6, row, "", st.rowErr)
		sw.setCell(7, row, "", st.rowErr)
		sw.setCell(8, row, fe.Error, st.rowErr)
		sw.setRowHeight(row, 20)
		row++
	}

	writeWarnRow := func(doc *Document, w Warning) {
		rowSt := st.text
		switch w.Severity {
		case SeverityError:
			rowSt = st.rowErr
		case SeverityWarn:
			rowSt = st.rowWarn
		}
		sw.setCell(1, row, doc.Quality.SourceFile, rowSt)
		sw.setCell(2, row, string(doc.Header.DocType), rowSt)
		sw.setCell(3, row, doc.Header.Number, rowSt)
		sw.setCell(4, row, string(w.Severity), rowSt)
		sw.setCell(5, row, w.Code, rowSt)
		sw.setCell(6, row, w.Field, rowSt)
		if w.Row > 0 {
			sw.setCell(7, row, w.Row, st.intCell)
		} else {
			sw.setCell(7, row, "", rowSt)
		}
		sw.setCell(8, row, w.Message, rowSt)
		sw.setRowHeight(row, 20)
		row++
	}

	writeDocWarnings := func(doc *Document) {
		seenMissingFields := make(map[string]bool)
		hasMissingCurrency := false
		for _, w := range doc.Warnings {
			if w.Code == "MISSING_REQUIRED_NUMBER" && w.Field != "" {
				seenMissingFields[w.Field] = true
			}
			if w.Code == "MISSING_CURRENCY" {
				hasMissingCurrency = true
			}
			writeWarnRow(doc, w)
		}
		if (doc.Quality.Profile == ProfileMD || doc.Quality.Profile == ProfileAuto) && isUnknownCurrency(doc.Header.Currency) && !hasMissingCurrency {
			writeWarnRow(doc, Warning{
				Severity: SeverityWarn,
				Code:     "MISSING_CURRENCY",
				Field:    "header.currency",
				Row:      0,
				Message:  "Не определена валюта документа — требуется ручная проверка",
			})
		}
		// Если ExportExcel вызван напрямую до Validate, всё равно фиксируем пропущенные обязательные числовые поля.
		if doc.Header.Totals.Origin(FieldTotalWithVAT) == OriginMissing && !seenMissingFields["header.totals.total_with_vat"] {
			writeWarnRow(doc, Warning{
				Severity: SeverityWarn,
				Code:     "MISSING_REQUIRED_NUMBER",
				Field:    "header.totals.total_with_vat",
				Row:      0,
				Message:  "Не распознана итоговая сумма документа «Всего с НДС»",
			})
		}
		for i, it := range doc.Items {
			r := i + 1
			if it.Origin(FieldQuantity) == OriginMissing {
				fld := fmt.Sprintf("items[%d].quantity", i)
				if !seenMissingFields[fld] {
					writeWarnRow(doc, Warning{
						Severity: SeverityWarn,
						Code:     "MISSING_REQUIRED_NUMBER",
						Field:    fld,
						Row:      r,
						Message:  fmt.Sprintf("Строка %d: не распознано обязательное числовое поле «Количество»", r),
					})
				}
			}
			if it.Origin(FieldPrice) == OriginMissing {
				fld := fmt.Sprintf("items[%d].price", i)
				if !seenMissingFields[fld] {
					writeWarnRow(doc, Warning{
						Severity: SeverityWarn,
						Code:     "MISSING_REQUIRED_NUMBER",
						Field:    fld,
						Row:      r,
						Message:  fmt.Sprintf("Строка %d: не распознано обязательное числовое поле «Цена»", r),
					})
				}
			}
			if it.Origin(FieldAmountWithVAT) == OriginMissing && it.Origin(FieldAmountWithoutVAT) == OriginMissing {
				fld := fmt.Sprintf("items[%d].amount_with_vat", i)
				if !seenMissingFields[fld] {
					writeWarnRow(doc, Warning{
						Severity: SeverityWarn,
						Code:     "MISSING_REQUIRED_NUMBER",
						Field:    fld,
						Row:      r,
						Message:  fmt.Sprintf("Строка %d: не распознана итоговая сумма строки (отсутствуют «Сумма с НДС» и «Сумма без НДС»)", r),
					})
				}
			}
		}
	}

	for _, doc := range res.Documents {
		if doc == nil {
			continue
		}
		writeDocWarnings(doc)
	}

	for _, rej := range res.Rejected {
		if rej.Document == nil {
			continue
		}
		reason := strings.TrimSpace(rej.Reason)
		if reason == "" {
			reason = fmt.Sprintf("Отклонён строгой проверкой (%s)", statusLabel(rej.Document.ValidationStatus))
		}
		writeWarnRow(rej.Document, Warning{
			Severity: SeverityError,
			Code:     "STRICT_REJECTED",
			Field:    "validation_status",
			Row:      0,
			Message:  reason,
		})
		writeDocWarnings(rej.Document)
	}

	sw.applyColWidths()
	return sw.err
}

func fieldSeverity(doc *Document, field string) WarningSeverity {
	var best WarningSeverity
	for _, w := range doc.Warnings {
		if w.Field == field || strings.HasPrefix(w.Field, field+".") {
			if w.Severity == SeverityError {
				return SeverityError
			}
			if w.Severity == SeverityWarn {
				best = SeverityWarn
			}
		}
	}
	return best
}

func pickTextStyle(doc *Document, field string, st excelStyles) int {
	switch fieldSeverity(doc, field) {
	case SeverityError:
		return st.textErr
	case SeverityWarn:
		return st.textWarn
	default:
		return st.text
	}
}

func pickCodeStyle(doc *Document, field string, st excelStyles) int {
	switch fieldSeverity(doc, field) {
	case SeverityError:
		return st.textErr
	case SeverityWarn:
		return st.textWarn
	default:
		return st.textCode
	}
}

func pickDateStyle(doc *Document, field string, st excelStyles) int {
	if fieldSeverity(doc, field) == SeverityError {
		return st.dateErr
	}
	return st.date
}

func pickMoneyStyle(doc *Document, field string, st excelStyles) int {
	switch fieldSeverity(doc, field) {
	case SeverityError:
		return st.moneyErr
	case SeverityWarn:
		return st.moneyWarn
	default:
		return st.money
	}
}

func maxSeverity(warnings []Warning) WarningSeverity {
	var best WarningSeverity
	for _, w := range warnings {
		if w.Severity == SeverityError {
			return SeverityError
		}
		if w.Severity == SeverityWarn {
			best = SeverityWarn
		}
	}
	return best
}

func itemFieldSeverity(warnings []Warning, itemIdx int, field string, rowSev WarningSeverity) WarningSeverity {
	target := fmt.Sprintf("items[%d].%s", itemIdx, field)
	itemPrefix := fmt.Sprintf("items[%d]", itemIdx)
	var best WarningSeverity
	for _, w := range warnings {
		matched := w.Field == target || w.Field == itemPrefix ||
			(w.Field == itemPrefix+".amount" && (field == FieldAmountWithoutVAT || field == FieldAmountWithVAT))
		if !matched {
			continue
		}
		if w.Severity == SeverityError {
			return SeverityError
		}
		if w.Severity == SeverityWarn {
			best = SeverityWarn
		}
	}
	if best != "" {
		return best
	}
	if rowSev == SeverityError {
		return SeverityError
	}
	return ""
}

type originFieldSpec struct {
	key   string
	label string
}

func formatOriginsNote(origins map[string]ValueOrigin, specs []originFieldSpec) string {
	if len(origins) == 0 {
		return ""
	}
	var computed, missing []string
	for _, sp := range specs {
		switch origins[sp.key] {
		case OriginComputed:
			computed = append(computed, sp.label)
		case OriginMissing:
			missing = append(missing, sp.label)
		}
	}
	var parts []string
	if len(computed) > 0 {
		parts = append(parts, "Вычислено: "+strings.Join(computed, ", "))
	}
	if len(missing) > 0 {
		parts = append(parts, "Не распознано: "+strings.Join(missing, ", "))
	}
	return strings.Join(parts, "; ")
}

func formatTotalsOriginNote(t Totals) string {
	return formatOriginsNote(t.FieldOrigins, []originFieldSpec{
		{FieldAmountWithoutVAT, "Сумма без НДС"},
		{FieldVATAmount, "Сумма НДС"},
		{FieldTotalWithVAT, "Всего с НДС"},
	})
}

func formatItemOriginNote(it LineItem) string {
	return formatOriginsNote(it.FieldOrigins, []originFieldSpec{
		{FieldQuantity, "Количество"},
		{FieldPrice, "Цена"},
		{FieldAmountWithoutVAT, "Сумма без НДС"},
		{FieldVATAmount, "Сумма НДС"},
		{FieldAmountWithVAT, "Сумма с НДС"},
	})
}

func statusLabel(s ValidationStatus) string {
	switch s {
	case StatusOK:
		return "ОК"
	case StatusWarnings:
		return "Требует проверки"
	case StatusErrors:
		return "Ошибки сверки"
	default:
		return string(s)
	}
}

func statusStyle(s ValidationStatus, st excelStyles) int {
	switch s {
	case StatusOK:
		return st.statusOK
	case StatusWarnings:
		return st.statusWarn
	case StatusErrors:
		return st.statusErr
	default:
		return st.text
	}
}

func joinWarnings(ws []Warning) string {
	if len(ws) == 0 {
		return ""
	}
	parts := make([]string, len(ws))
	for i, w := range ws {
		parts[i] = w.Message
	}
	return strings.Join(parts, "; ")
}

func verifyLabel(v *VerifyMeta) string {
	if v == nil || !v.Checked {
		return "Не выполнялась"
	}
	if v.Improved {
		return "Уточнено перепроверкой"
	}
	if v.UngroundedFields > 0 {
		return fmt.Sprintf("Неподтвержд. полей: %d", v.UngroundedFields)
	}
	if v.RepairedFields > 0 {
		return fmt.Sprintf("Исправлено по тексту: %d", v.RepairedFields)
	}
	return "Подтверждено"
}

func pickCurrencyCell(doc *Document, st excelStyles) (val string, styleID int, comment string) {
	if doc != nil && isUnknownCurrency(doc.Header.Currency) {
		return "Не определена", st.missing, "Валюта документа не определена"
	}
	if doc == nil {
		return "", st.text, ""
	}
	return doc.Header.Currency, st.text, ""
}
