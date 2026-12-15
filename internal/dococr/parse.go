package dococr

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

type flexInt struct {
	val int
}

func (f *flexInt) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		f.val = 0
		return nil
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		var u string
		if err := json.Unmarshal(data, &u); err == nil {
			s = strings.TrimSpace(u)
		}
	}
	if s == "" {
		f.val = 0
		return nil
	}
	if v, err := strconv.Atoi(s); err == nil {
		f.val = v
		return nil
	}
	if d, err := parseDecimalString(s); err == nil {
		f.val = int(d.IntPart())
		return nil
	}
	return nil
}

type flexWarning struct {
	val *Warning
}

func (f *flexWarning) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var msg string
		if err := json.Unmarshal(data, &msg); err == nil {
			msg = strings.TrimSpace(msg)
			if msg != "" {
				f.val = &Warning{
					Severity: SeverityWarn,
					Code:     "MODEL_NOTE",
					Message:  msg,
				}
			}
			return nil
		}
	}
	var w Warning
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	if strings.TrimSpace(w.Message) != "" || strings.TrimSpace(w.Code) != "" {
		if w.Severity == "" {
			w.Severity = SeverityWarn
		}
		f.val = &w
	}
	return nil
}

// flexDecimal устойчиво парсит числа из JSON LLM: числа (123.45), строки ("1 234,56"),
// явный ноль ("0", "0.00"), а также пустые строки, "-"/"—" и null (OriginMissing).
type flexDecimal struct {
	val    decimal.Decimal
	origin ValueOrigin
}

func (f flexDecimal) effectiveOrigin() ValueOrigin {
	if f.origin == "" {
		return OriginMissing
	}
	return f.origin
}

func (f *flexDecimal) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		f.val = decimal.Zero
		f.origin = OriginMissing
		return nil
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) {
		var unquoted string
		if err := json.Unmarshal(data, &unquoted); err == nil {
			s = unquoted
		} else {
			s = strings.Trim(s, `"`)
		}
	}
	d, origin, err := parseDecimalWithOrigin(s)
	if err != nil {
		f.val = decimal.Zero
		f.origin = OriginMissing
		return err
	}
	f.val = d
	f.origin = origin
	return nil
}

type lenientDecimal struct {
	val        decimal.Decimal
	origin     ValueOrigin
	rawInvalid string
}

func (f lenientDecimal) effectiveOrigin() ValueOrigin {
	if f.origin == "" {
		return OriginMissing
	}
	return f.origin
}

func (f *lenientDecimal) UnmarshalJSON(data []byte) error {
	var strict flexDecimal
	if err := strict.UnmarshalJSON(data); err == nil {
		f.val = strict.val
		f.origin = strict.effectiveOrigin()
		f.rawInvalid = ""
		return nil
	}
	raw := strings.TrimSpace(string(data))
	if strings.HasPrefix(raw, `"`) && strings.HasSuffix(raw, `"`) {
		var u string
		if json.Unmarshal(data, &u) == nil {
			raw = strings.TrimSpace(u)
		}
	}
	f.val = decimal.Zero
	f.origin = OriginMissing
	f.rawInvalid = raw
	return nil
}

var (
	reTrailingCurrency = regexp.MustCompile(`(?i)(?:\s*(?:₽|руб\.?\s*(?:пмр)?|rub|mdl|lei|leu|лей|леев|ron|usd|eur|byn|kzt|uah|cny|коп\.?|бан\.?|bani|р\.?|\$|€|₸|¥))+$`)
	reHyphenDecimal    = regexp.MustCompile(`^(-?\d+)-(\d{2})$`)
)

func isMissingDecimalToken(s string) bool {
	s = strings.TrimSpace(s)
	return s == "" || s == "-" || s == "—" || s == "–" || strings.EqualFold(s, "null")
}

func parseDecimalWithOrigin(s string) (decimal.Decimal, ValueOrigin, error) {
	if isMissingDecimalToken(s) {
		return decimal.Zero, OriginMissing, nil
	}
	d, err := parseDecimalValue(s)
	if err != nil {
		return decimal.Zero, OriginMissing, err
	}
	return d, OriginParsed, nil
}

func parseDecimalString(s string) (decimal.Decimal, error) {
	if isMissingDecimalToken(s) {
		return decimal.Zero, nil
	}
	return parseDecimalValue(s)
}

func parseDecimalValue(s string) (decimal.Decimal, error) {
	s = strings.TrimSpace(s)
	// Убираем пробелы (обычные и неразрывные), разделители тысяч (включая апостроф) и символы валюты.
	s = strings.ReplaceAll(s, "\u00a0", "")
	s = strings.ReplaceAll(s, "\u202f", "")
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "'", "")
	s = strings.ReplaceAll(s, "’", "")
	s = reTrailingCurrency.ReplaceAllString(s, "")
	s = strings.TrimRight(s, ".")

	// Определяем десятичный и тысячный разделители с учётом европейского (1.234,56)
	// и англо-американского (1,234.56) форматов, а также многоразрядных чисел (1,000,000).
	hasComma := strings.Contains(s, ",")
	hasDot := strings.Contains(s, ".")
	switch {
	case hasComma && hasDot:
		if strings.LastIndexByte(s, ',') > strings.LastIndexByte(s, '.') {
			s = strings.ReplaceAll(s, ".", "")
			s = strings.ReplaceAll(s, ",", ".")
		} else {
			s = strings.ReplaceAll(s, ",", "")
		}
	case hasComma:
		if strings.Count(s, ",") > 1 {
			s = strings.ReplaceAll(s, ",", "")
		} else {
			s = strings.ReplaceAll(s, ",", ".")
		}
	case hasDot && strings.Count(s, ".") > 1:
		s = strings.ReplaceAll(s, ".", "")
	case !hasComma && !hasDot:
		if m := reHyphenDecimal.FindStringSubmatch(s); len(m) == 3 {
			s = m[1] + "." + m[2]
		}
	}

	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero, fmt.Errorf("некорректное число %q: %w", s, err)
	}
	return d, nil
}

type wireDocument struct {
	Header struct {
		DocType        string       `json:"doc_type"`
		Number         string       `json:"number"`
		Date           string       `json:"date"`
		Currency       string       `json:"currency"`
		Seller         Counterparty `json:"seller"`
		Buyer          Counterparty `json:"buyer"`
		Contract       string       `json:"contract"`
		PaymentPurpose string       `json:"payment_purpose"`
		Department     string       `json:"department"`
		MOL            string       `json:"mol"`
		Phone          string       `json:"phone"`
		IssuedBy       string       `json:"issued_by"`
		BaseDocument   string       `json:"base_document"`
		Totals         struct {
			AmountWithoutVAT lenientDecimal `json:"amount_without_vat"`
			VATAmount        lenientDecimal `json:"vat_amount"`
			TotalWithVAT     lenientDecimal `json:"total_with_vat"`
			IsPageSubtotal   bool           `json:"is_page_subtotal"`
		} `json:"totals"`
	} `json:"header"`
	Items []struct {
		LineNo           flexInt        `json:"line_no"`
		Name             string         `json:"name"`
		Article          string         `json:"article"`
		Unit             string         `json:"unit"`
		Quantity         lenientDecimal `json:"quantity"`
		Price            lenientDecimal `json:"price"`
		VATRate          string         `json:"vat_rate"`
		AmountWithoutVAT lenientDecimal `json:"amount_without_vat"`
		VATAmount        lenientDecimal `json:"vat_amount"`
		AmountWithVAT    lenientDecimal `json:"amount_with_vat"`
		Confidence       float64        `json:"confidence"`
		SourcePage       flexInt        `json:"source_page"`
		PagePosition     flexInt        `json:"page_position"`
	} `json:"items"`
	Quality struct {
		Confidence      float64            `json:"confidence"`
		FieldConfidence map[string]float64 `json:"field_confidence"`
		RawNotes        string             `json:"raw_notes"`
	} `json:"quality"`
	Warnings []flexWarning `json:"warnings"`
}

// ParseLLMResponse очищает ответ модели (markdown-блоки, поясняющий текст)
// и разбирает строгий JSON в структуру Document.
func ParseLLMResponse(raw string) (*Document, error) {
	cleaned := extractJSONObject(raw)
	if cleaned == "" {
		return nil, fmt.Errorf("dococr: ответ модели не содержит JSON-объекта")
	}

	var w wireDocument
	if err := json.Unmarshal([]byte(cleaned), &w); err != nil {
		return nil, fmt.Errorf("dococr: ошибка разбора JSON ответа модели: %w", err)
	}

	currency := normalizeCurrency(cleanTextValue(w.Header.Currency))

	doc := &Document{
		Header: Header{
			DocType:        normalizeDocType(w.Header.DocType),
			Number:         cleanTextValue(w.Header.Number),
			Date:           normalizeDate(cleanTextValue(w.Header.Date)),
			Currency:       currency,
			Seller:         cleanCounterparty(w.Header.Seller),
			Buyer:          cleanCounterparty(w.Header.Buyer),
			Contract:       cleanTextValue(w.Header.Contract),
			PaymentPurpose: cleanTextValue(w.Header.PaymentPurpose),
			Department:     cleanTextValue(w.Header.Department),
			MOL:            cleanTextValue(w.Header.MOL),
			Phone:          cleanTextValue(w.Header.Phone),
			IssuedBy:       cleanTextValue(w.Header.IssuedBy),
			BaseDocument:   cleanTextValue(w.Header.BaseDocument),
			Totals: Totals{
				AmountWithoutVAT: w.Header.Totals.AmountWithoutVAT.val,
				VATAmount:        w.Header.Totals.VATAmount.val,
				TotalWithVAT:     w.Header.Totals.TotalWithVAT.val,
				IsPageSubtotal:   w.Header.Totals.IsPageSubtotal,
				FieldOrigins: map[string]ValueOrigin{
					FieldAmountWithoutVAT: w.Header.Totals.AmountWithoutVAT.effectiveOrigin(),
					FieldVATAmount:        w.Header.Totals.VATAmount.effectiveOrigin(),
					FieldTotalWithVAT:     w.Header.Totals.TotalWithVAT.effectiveOrigin(),
				},
			},
		},
		Items: make([]LineItem, 0, len(w.Items)),
		Quality: QualityMeta{
			Confidence:      w.Quality.Confidence,
			FieldConfidence: w.Quality.FieldConfidence,
			RawNotes:        cleanTextValue(w.Quality.RawNotes),
		},
	}
	for _, fw := range w.Warnings {
		if fw.val != nil {
			doc.Warnings = append(doc.Warnings, *fw.val)
		}
	}

	recordTotalArtifact := func(field, label string, ld lenientDecimal) {
		if ld.rawInvalid == "" {
			return
		}
		doc.Warnings = append(doc.Warnings, Warning{
			Severity: SeverityWarn,
			Code:     "PARSE_TOTAL_NUMBER",
			Field:    "header.totals." + field,
			Message:  fmt.Sprintf("В итоге документа (%s) обнаружено нечисловое значение %q — поле помечено как не распознанное", label, ld.rawInvalid),
		})
	}
	recordTotalArtifact(FieldAmountWithoutVAT, "сумма без НДС", w.Header.Totals.AmountWithoutVAT)
	recordTotalArtifact(FieldVATAmount, "сумма НДС", w.Header.Totals.VATAmount)
	recordTotalArtifact(FieldTotalWithVAT, "всего с НДС", w.Header.Totals.TotalWithVAT)

	for i, it := range w.Items {
		lineNo := it.LineNo.val
		if lineNo <= 0 {
			lineNo = i + 1
		}
		recordNumArtifact := func(field, label string, ld lenientDecimal) {
			if ld.rawInvalid == "" {
				return
			}
			doc.Warnings = append(doc.Warnings, Warning{
				Severity: SeverityWarn,
				Code:     "PARSE_ITEM_NUMBER",
				Field:    fmt.Sprintf("items[%d].%s", i, field),
				Row:      i + 1,
				Message:  fmt.Sprintf("В строке %d (%s) обнаружено нечисловое значение %q — поле помечено как не распознанное", lineNo, label, ld.rawInvalid),
			})
		}
		recordNumArtifact(FieldQuantity, "количество", it.Quantity)
		recordNumArtifact(FieldPrice, "цена", it.Price)
		recordNumArtifact(FieldAmountWithoutVAT, "сумма без НДС", it.AmountWithoutVAT)
		recordNumArtifact(FieldVATAmount, "сумма НДС", it.VATAmount)
		recordNumArtifact(FieldAmountWithVAT, "сумма с НДС", it.AmountWithVAT)

		doc.Items = append(doc.Items, LineItem{
			LineNo:           lineNo,
			Name:             cleanTextValue(it.Name),
			Article:          cleanTextValue(it.Article),
			Unit:             cleanTextValue(it.Unit),
			Quantity:         it.Quantity.val,
			Price:            it.Price.val,
			VATRate:          normalizeVATRate(cleanTextValue(it.VATRate)),
			AmountWithoutVAT: it.AmountWithoutVAT.val,
			VATAmount:        it.VATAmount.val,
			AmountWithVAT:    it.AmountWithVAT.val,
			Confidence:       it.Confidence,
			SourcePage:       it.SourcePage.val,
			PagePosition:     it.PagePosition.val,
			FieldOrigins: map[string]ValueOrigin{
				FieldQuantity:         it.Quantity.effectiveOrigin(),
				FieldPrice:            it.Price.effectiveOrigin(),
				FieldAmountWithoutVAT: it.AmountWithoutVAT.effectiveOrigin(),
				FieldVATAmount:        it.VATAmount.effectiveOrigin(),
				FieldAmountWithVAT:    it.AmountWithVAT.effectiveOrigin(),
			},
		})
	}

	return doc, nil
}

var (
	markdownFenceRe = regexp.MustCompile("(?s)```(?:json)?\\s*(.*?)\\s*```")
	thinkBlockRe    = regexp.MustCompile("(?is)<think>.*?</think>")
)

func isTemplatePlaceholder(s string) bool {
	if !strings.HasPrefix(s, "<") || !strings.HasSuffix(s, ">") {
		return false
	}
	inner := strings.ToLower(strings.TrimSpace(s[1 : len(s)-1]))
	if inner == "" || inner == "..." {
		return true
	}
	exactPlaceholders := map[string]bool{
		"string": true, "number": true, "int": true, "float": true, "decimal": true,
		"date": true, "yyyy-mm-dd": true, "empty": true, "none": true, "null": true, "n/a": true,
		"огрн": true, "адрес": true, "основание/договор": true, "назначение платежа": true,
		"единица измерения": true, "сумма без ндс": true, "сумма ндс": true, "сумма с ндс": true,
		"пусто": true, "неизвестно": true,
	}
	if exactPlaceholders[inner] {
		return true
	}
	prefixes := []string{
		"один из ", "номер документа", "yyyy-mm-dd", "код валюты",
		"наименование ", "инн ", "кпп ", "расчётный счет", "расчётный счёт", "расчетный счет",
		"бик ", "итого ", "артикул ", "количество,", "цена,", "ставка ндс:",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(inner, p) {
			return true
		}
	}
	return false
}

func cleanTextValue(raw string) string {
	s := strings.TrimSpace(raw)
	if isTemplatePlaceholder(s) {
		return ""
	}
	return s
}

// extractJSONObject извлекает JSON-объект из строки, убирая блоки <think>...</think>,
// обёртки ```json ... ``` и посторонний текст вокруг (включая примечания с фигурными скобками {..} после JSON).
func extractJSONObject(raw string) string {
	s := strings.TrimSpace(thinkBlockRe.ReplaceAllString(raw, ""))
	if idx := strings.Index(strings.ToLower(s), "<think>"); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	for _, m := range markdownFenceRe.FindAllStringSubmatch(s, -1) {
		if len(m) == 2 && strings.Contains(m[1], "{") {
			if cand := pickBestJSONObject(strings.TrimSpace(m[1])); cand != "" && json.Valid([]byte(cand)) {
				return cand
			}
		}
	}
	return pickBestJSONObject(s)
}

func pickBestJSONObject(s string) string {
	candidates := extractBalancedJSONObjects(s)
	bestValid := ""
	for _, cand := range candidates {
		if json.Valid([]byte(cand)) {
			if bestValid == "" || len(cand) > len(bestValid) {
				bestValid = cand
			}
		}
	}
	if bestValid != "" {
		return bestValid
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end < start {
		return ""
	}
	return strings.TrimSpace(s[start : end+1])
}

func extractBalancedJSONObjects(s string) []string {
	var out []string
	depth := 0
	inStr := false
	escaped := false
	start := -1

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inStr {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			if depth > 0 {
				inStr = true
			}
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			if depth > 0 {
				depth--
				if depth == 0 && start >= 0 {
					out = append(out, strings.TrimSpace(s[start:i+1]))
					start = -1
				}
			}
		}
	}
	return out
}

func normalizeAccountField(raw string) string {
	cleaned := cleanTextValue(raw)
	if IsIBANFormat(cleaned) {
		return NormalizeIBAN(cleaned)
	}
	return digitsOnly(cleaned)
}

func normalizeBIKField(raw string) string {
	cleaned := cleanTextValue(raw)
	compact := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(cleaned, " ", ""), "-", ""))
	if looksLikeBICSwift(compact) {
		return compact
	}
	return digitsOnly(cleaned)
}

func cleanCounterparty(c Counterparty) Counterparty {
	c.Name = cleanTextValue(c.Name)
	c.INN = digitsOnly(c.INN)
	c.KPP = strings.ToUpper(cleanTextValue(c.KPP))
	c.OGRN = digitsOnly(c.OGRN)
	c.Account = normalizeAccountField(c.Account)
	c.BIK = normalizeBIKField(c.BIK)
	c.BankName = cleanTextValue(c.BankName)
	c.Address = cleanTextValue(c.Address)
	return c
}

func digitsOnly(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func normalizeDocType(raw string) DocType {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case s == "" || s == "прочий" || s == "другой" || s == "other" || s == "altele":
		return DocTypeOther
	case strings.Contains(s, "factură fiscal") || strings.Contains(s, "factura fiscal") ||
		strings.Contains(s, "налоговая накладная") || s == "налоговаянакладная" ||
		strings.Contains(s, "fiscal invoice") || strings.Contains(s, "tax invoice"):
		return DocTypeFiscalInvoice
	case strings.Contains(s, "упд") || strings.Contains(s, "универсальн") || s == "upd":
		return DocTypeUPD
	case strings.Contains(s, "торг-12") || strings.Contains(s, "торг12") || strings.Contains(s, "товарная накладная") || strings.Contains(s, "waybill"):
		return DocTypeTORG12
	case strings.Contains(s, "требован") || s == "накладнаятребование" || s == "требованиенакладная" || strings.Contains(s, "м-11"):
		return DocTypeRequisition
	case strings.Contains(s, "приходная накладная") || s == "приходнаянакладная":
		return DocTypeIncomingWaybill
	case strings.Contains(s, "расходная накладная") || s == "расходнаянакладная":
		return DocTypeOutgoingWaybill
	case strings.Contains(s, "счет-фактур") || strings.Contains(s, "счёт-фактур") || strings.Contains(s, "счетфактур") || strings.Contains(s, "vat invoice"):
		return DocTypeInvoiceVAT
	case strings.Contains(s, "счет на оплату") || strings.Contains(s, "счёт на оплату") || s == "счет" || s == "счёт" || s == "счетнаоплату" ||
		strings.Contains(s, "cont de plat") || strings.Contains(s, "invoice"):
		return DocTypeInvoice
	case strings.Contains(s, "акт") || s == "act" || strings.Contains(s, "act de"):
		return DocTypeAct
	case strings.Contains(s, "платеж") || strings.Contains(s, "платёж") || strings.Contains(s, "ordin de plat") || strings.Contains(s, "payment"):
		return DocTypePaymentOrder
	case strings.Contains(s, "чек") || strings.Contains(s, "bon fiscal") || strings.Contains(s, "receipt"):
		return DocTypeCashReceipt
	default:
		return DocTypeOther
	}
}

var (
	reRuTextDate      = regexp.MustCompile(`(?i)[«"'\s]*(\d{1,2})[»"'\s]+([а-яё]+|[a-zîâăşţșț]+)\s+(\d{4})(?:\s*(?:г\.?|anul))?`)
	reSpacedQuoteDate = regexp.MustCompile(`[«"']\s*(\d{1,2})\s*[»"']\s*(\d{1,2})\s+(\d{4})\s*(?:г\.?)?`)
)

func normalizeDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// Отрезаем хвостовое время ISO-формата 2026-01-15T10:20:30Z.
	if len(s) > 10 && (s[10] == 'T' || s[10] == ' ') {
		if t, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return t.Format("2006-01-02")
		}
	}
	layouts := []string{
		"2006-01-02",
		"02.01.2006",
		"2.01.2006",
		"02.01.06",
		"2.01.06",
		"02/01/2006",
		"02/01/06",
		"02-01-2006",
		"2006.01.02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format("2006-01-02")
		}
	}
	if m := reSpacedQuoteDate.FindStringSubmatch(s); len(m) == 4 {
		day, errD := strconv.Atoi(m[1])
		month, errM := strconv.Atoi(m[2])
		year, errY := strconv.Atoi(m[3])
		if errD == nil && errM == nil && errY == nil && day >= 1 && day <= 31 && month >= 1 && month <= 12 && year >= 1900 && year <= 2200 {
			return fmt.Sprintf("%04d-%02d-%02d", year, month, day)
		}
	}
	if m := reRuTextDate.FindStringSubmatch(s); len(m) == 4 {
		day, errD := strconv.Atoi(m[1])
		year, errY := strconv.Atoi(m[3])
		month := ruOrRoMonthNumber(m[2])
		if errD == nil && errY == nil && day >= 1 && day <= 31 && month >= 1 && month <= 12 && year >= 1900 && year <= 2200 {
			return fmt.Sprintf("%04d-%02d-%02d", year, month, day)
		}
	}
	return s
}

func ruOrRoMonthNumber(name string) int {
	if m := ruMonthNumber(name); m != 0 {
		return m
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "ianuarie", "ian":
		return 1
	case "februarie", "feb":
		return 2
	case "martie", "mar":
		return 3
	case "aprilie", "apr":
		return 4
	case "mai":
		return 5
	case "iunie", "iun":
		return 6
	case "iulie", "iul":
		return 7
	case "august", "aug":
		return 8
	case "septembrie", "sep", "sept":
		return 9
	case "octombrie", "oct":
		return 10
	case "noiembrie", "noem", "noi":
		return 11
	case "decembrie", "dec":
		return 12
	default:
		return 0
	}
}

func normalizeVATRate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	low := strings.ToLower(s)
	if strings.Contains(low, "без") || strings.Contains(low, "fără") || strings.Contains(low, "fara") ||
		strings.Contains(low, "scutit") || strings.Contains(low, "neimpozabil") || low == "-" || low == "none" {
		return "Без НДС"
	}
	return s
}
