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
// пустые строки, "-"/"—" и null.
type flexDecimal struct {
	val decimal.Decimal
}

func (f *flexDecimal) UnmarshalJSON(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" || s == "null" {
		f.val = decimal.Zero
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
	d, err := parseDecimalString(s)
	if err != nil {
		return err
	}
	f.val = d
	return nil
}

func parseDecimalString(s string) (decimal.Decimal, error) {
	s = strings.TrimSpace(s)
	if s == "" || s == "-" || s == "—" || s == "–" || strings.EqualFold(s, "null") {
		return decimal.Zero, nil
	}
	// Убираем пробелы (обычные и неразрывные), разделители тысяч (включая апостроф) и символы валюты.
	s = strings.ReplaceAll(s, "\u00a0", "")
	s = strings.ReplaceAll(s, "\u202f", "")
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "'", "")
	s = strings.ReplaceAll(s, "’", "")
	s = strings.TrimRight(s, "₽рРрубRUB.")
	// Если есть и запятая, и точка — запятая скорее всего разделитель тысяч,
	// иначе запятая — десятичный разделитель.
	if strings.Contains(s, ",") {
		if strings.Contains(s, ".") {
			s = strings.ReplaceAll(s, ",", "")
		} else {
			s = strings.ReplaceAll(s, ",", ".")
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
		Totals         struct {
			AmountWithoutVAT flexDecimal `json:"amount_without_vat"`
			VATAmount        flexDecimal `json:"vat_amount"`
			TotalWithVAT     flexDecimal `json:"total_with_vat"`
		} `json:"totals"`
	} `json:"header"`
	Items []struct {
		LineNo           flexInt     `json:"line_no"`
		Name             string      `json:"name"`
		Article          string      `json:"article"`
		Unit             string      `json:"unit"`
		Quantity         flexDecimal `json:"quantity"`
		Price            flexDecimal `json:"price"`
		VATRate          string      `json:"vat_rate"`
		AmountWithoutVAT flexDecimal `json:"amount_without_vat"`
		VATAmount        flexDecimal `json:"vat_amount"`
		AmountWithVAT    flexDecimal `json:"amount_with_vat"`
		Confidence       float64     `json:"confidence"`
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

	currency := strings.ToUpper(strings.TrimSpace(w.Header.Currency))
	if currency == "" || currency == "РУБ" || currency == "РУБ." || currency == "₽" {
		currency = "RUB"
	}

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
			Totals: Totals{
				AmountWithoutVAT: w.Header.Totals.AmountWithoutVAT.val,
				VATAmount:        w.Header.Totals.VATAmount.val,
				TotalWithVAT:     w.Header.Totals.TotalWithVAT.val,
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

	for i, it := range w.Items {
		lineNo := it.LineNo.val
		if lineNo <= 0 {
			lineNo = i + 1
		}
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
		})
	}

	return doc, nil
}

var (
	markdownFenceRe = regexp.MustCompile("(?s)```(?:json)?\\s*(.*?)\\s*```")
	thinkBlockRe    = regexp.MustCompile("(?is)<think>.*?</think>")
)

func cleanTextValue(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "<") && strings.HasSuffix(s, ">") {
		return ""
	}
	return s
}

// extractJSONObject извлекает JSON-объект из строки, убирая блоки <think>...</think>,
// обёртки ```json ... ``` и посторонний текст до первой '{' и после последней '}'.
func extractJSONObject(raw string) string {
	s := strings.TrimSpace(thinkBlockRe.ReplaceAllString(raw, ""))
	if m := markdownFenceRe.FindStringSubmatch(s); len(m) == 2 {
		s = strings.TrimSpace(m[1])
	}
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start < 0 || end < start {
		return ""
	}
	return strings.TrimSpace(s[start : end+1])
}

func cleanCounterparty(c Counterparty) Counterparty {
	c.Name = cleanTextValue(c.Name)
	c.INN = digitsOnly(c.INN)
	c.KPP = strings.ToUpper(cleanTextValue(c.KPP))
	c.OGRN = digitsOnly(c.OGRN)
	c.Account = digitsOnly(c.Account)
	c.BIK = digitsOnly(c.BIK)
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
	case s == "" || s == "прочий" || s == "другой" || s == "other":
		return DocTypeOther
	case strings.Contains(s, "упд") || strings.Contains(s, "универсальн") || s == "upd":
		return DocTypeUPD
	case strings.Contains(s, "торг-12") || strings.Contains(s, "торг12") || strings.Contains(s, "товарная накладная") || strings.Contains(s, "waybill"):
		return DocTypeTORG12
	case strings.Contains(s, "счет-фактур") || strings.Contains(s, "счёт-фактур") || strings.Contains(s, "счетфактур") || strings.Contains(s, "vat invoice"):
		return DocTypeInvoiceVAT
	case strings.Contains(s, "счет на оплату") || strings.Contains(s, "счёт на оплату") || s == "счет" || s == "счёт" || s == "счетнаоплату" || strings.Contains(s, "invoice"):
		return DocTypeInvoice
	case strings.Contains(s, "акт") || s == "act":
		return DocTypeAct
	case strings.Contains(s, "платеж") || strings.Contains(s, "платёж") || strings.Contains(s, "payment"):
		return DocTypePaymentOrder
	case strings.Contains(s, "чек") || strings.Contains(s, "receipt"):
		return DocTypeCashReceipt
	default:
		return DocTypeOther
	}
}

func normalizeDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	layouts := []string{
		"2006-01-02",
		"02.01.2006",
		"02/01/2006",
		"02-01-2006",
		"2006.01.02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format("2006-01-02")
		}
	}
	return s
}

func normalizeVATRate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	low := strings.ToLower(s)
	if strings.Contains(low, "без") || low == "-" || low == "none" {
		return "Без НДС"
	}
	return s
}
