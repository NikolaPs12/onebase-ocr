package dococr

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

var (
	pennyTol = decimal.NewFromFloat(0.02)
	vatTol   = decimal.NewFromFloat(0.05)
	hundred  = decimal.NewFromInt(100)

	kppRe = regexp.MustCompile(`^\d{4}[\dA-Z]{2}\d{3}$`)
	bikRe = regexp.MustCompile(`^04\d{7}$`)
)

// Validate выполняет бухгалтерскую, арифметическую и реквизитную сверку документа.
// При расхождениях не возвращает ошибку, а заполняет Warnings и ValidationStatus.
func Validate(doc *Document) {
	if doc == nil {
		return
	}

	// Сбрасываем старые расчётные предупреждения перед повторной проверкой,
	// сохраняя предупреждения от модели и системные предупреждения этапа OCR/парсинга.
	var preservedWarnings []Warning
	for _, w := range doc.Warnings {
		if strings.HasPrefix(w.Code, "MODEL_") || w.Code == "" ||
			w.Code == "PDF_PAGES_TRUNCATED" || w.Code == "LLM_OUTPUT_TRUNCATED" ||
			strings.HasPrefix(w.Code, "PARSE_") {
			if w.Code == "" {
				w.Code = "MODEL_NOTE"
			}
			preservedWarnings = append(preservedWarnings, w)
		}
	}
	doc.Warnings = preservedWarnings

	addWarn := func(sev WarningSeverity, code, field string, row int, msg string) {
		w := Warning{
			Severity: sev,
			Code:     code,
			Field:    field,
			Row:      row,
			Message:  msg,
		}
		doc.Warnings = append(doc.Warnings, w)
		if row > 0 && row <= len(doc.Items) {
			doc.Items[row-1].Warnings = append(doc.Items[row-1].Warnings, w)
		}
	}

	// 1. Обязательные поля шапки.
	if doc.Header.DocType == "" || doc.Header.DocType == DocTypeOther {
		addWarn(SeverityWarn, "DOC_TYPE_UNKNOWN", "header.doc_type", 0, "Тип документа не определён однозначно")
	}
	if doc.Header.Number == "" && doc.Header.DocType != DocTypeCashReceipt {
		addWarn(SeverityWarn, "MISSING_NUMBER", "header.number", 0, "Не распознан номер документа")
	}
	if doc.Header.Date == "" {
		addWarn(SeverityWarn, "MISSING_DATE", "header.date", 0, "Не распознана дата документа")
	} else if dt, err := time.Parse("2006-01-02", doc.Header.Date); err != nil {
		addWarn(SeverityError, "INVALID_DATE", "header.date", 0, fmt.Sprintf("Некорректный формат даты %q (ожидается YYYY-MM-DD)", doc.Header.Date))
	} else if dt.Year() < 1995 || dt.Year() > 2100 {
		addWarn(SeverityError, "INVALID_DATE", "header.date", 0, fmt.Sprintf("Некорректный год даты документа %q (допустимый диапазон 1995..2100)", doc.Header.Date))
	}

	// 2. Реквизиты продавца и покупателя.
	if doc.Header.Seller.Name == "" {
		addWarn(SeverityWarn, "MISSING_SELLER", "header.seller.name", 0, "Не распознано наименование продавца/поставщика")
	}
	validateParty("header.seller", "продавец", doc.Header.Seller, addWarn)
	validateParty("header.buyer", "покупатель", doc.Header.Buyer, addWarn)

	// 3. Строки табличной части и подсчёт сумм.
	if len(doc.Items) == 0 && (requiresLineItems(doc.Header.DocType) || doc.Header.Totals.TotalWithVAT.IsPositive()) {
		addWarn(SeverityError, "EMPTY_ITEMS", "items", 0, "Отсутствуют строки табличной части документа")
	}

	sumNoVAT := decimal.Zero
	sumVAT := decimal.Zero
	sumWithVAT := decimal.Zero
	hasExplicitVATRate := false

	for i := range doc.Items {
		it := &doc.Items[i]
		it.Warnings = nil
		row := i + 1

		if strings.TrimSpace(it.Name) == "" {
			addWarn(SeverityWarn, "EMPTY_ITEM_NAME", fmt.Sprintf("items[%d].name", i), row, fmt.Sprintf("Строка %d: пустое наименование товара/услуги", row))
		}

		// Проверка Количество * Цена.
		if it.Quantity.IsPositive() && it.Price.IsPositive() {
			calc := it.Quantity.Mul(it.Price).Round(2)
			hasNoVAT := it.AmountWithoutVAT.IsPositive()
			hasWithVAT := it.AmountWithVAT.IsPositive()

			if hasNoVAT && hasWithVAT {
				diffNoVAT := calc.Sub(it.AmountWithoutVAT).Abs()
				diffWithVAT := calc.Sub(it.AmountWithVAT).Abs()
				if diffNoVAT.GreaterThan(pennyTol) && diffWithVAT.GreaterThan(pennyTol) {
					addWarn(
						SeverityError,
						"LINE_AMOUNT_MISMATCH",
						fmt.Sprintf("items[%d].amount", i),
						row,
						fmt.Sprintf("Строка %d (%s): Кол-во (%s) × Цена (%s) = %s не совпадает ни с суммой без НДС (%s), ни с суммой с НДС (%s)",
							row, it.Name, it.Quantity.String(), it.Price.String(), calc.StringFixed(2),
							it.AmountWithoutVAT.StringFixed(2), it.AmountWithVAT.StringFixed(2)),
					)
				}
			} else if hasNoVAT {
				if calc.Sub(it.AmountWithoutVAT).Abs().GreaterThan(pennyTol) {
					addWarn(
						SeverityError,
						"LINE_AMOUNT_MISMATCH",
						fmt.Sprintf("items[%d].amount_without_vat", i),
						row,
						fmt.Sprintf("Строка %d (%s): Кол-во (%s) × Цена (%s) = %s ≠ Сумма без НДС (%s)",
							row, it.Name, it.Quantity.String(), it.Price.String(), calc.StringFixed(2), it.AmountWithoutVAT.StringFixed(2)),
					)
				}
			} else if hasWithVAT {
				if calc.Sub(it.AmountWithVAT).Abs().GreaterThan(pennyTol) {
					addWarn(
						SeverityError,
						"LINE_AMOUNT_MISMATCH",
						fmt.Sprintf("items[%d].amount_with_vat", i),
						row,
						fmt.Sprintf("Строка %d (%s): Кол-во (%s) × Цена (%s) = %s ≠ Сумма с НДС (%s)",
							row, it.Name, it.Quantity.String(), it.Price.String(), calc.StringFixed(2), it.AmountWithVAT.StringFixed(2)),
					)
				}
			}
		}

		// Проверка СуммаБезНДС + НДС == СуммаСНДС (только если заполнена сумма без НДС,
		// чтобы в простых счетах без колонки «Без НДС» и со строкой «В том числе НДС» не было ложной ошибки).
		if it.AmountWithVAT.IsPositive() && it.AmountWithoutVAT.IsPositive() {
			expectedWithVAT := it.AmountWithoutVAT.Add(it.VATAmount)
			if expectedWithVAT.Sub(it.AmountWithVAT).Abs().GreaterThan(pennyTol) {
				addWarn(
					SeverityError,
					"LINE_TOTAL_MISMATCH",
					fmt.Sprintf("items[%d].amount_with_vat", i),
					row,
					fmt.Sprintf("Строка %d (%s): Без НДС (%s) + НДС (%s) = %s ≠ Всего с НДС (%s)",
						row, it.Name, it.AmountWithoutVAT.StringFixed(2), it.VATAmount.StringFixed(2),
						expectedWithVAT.StringFixed(2), it.AmountWithVAT.StringFixed(2)),
				)
			}
		}

		// Проверка ставки НДС.
		if ratePct, isNoVAT, ok := parseVATRate(it.VATRate); ok {
			hasExplicitVATRate = true
			if isNoVAT || ratePct.IsZero() {
				if it.VATAmount.Abs().GreaterThan(pennyTol) {
					addWarn(
						SeverityError,
						"LINE_VAT_MISMATCH",
						fmt.Sprintf("items[%d].vat_amount", i),
						row,
						fmt.Sprintf("Строка %d: указана ставка %q, но сумма НДС = %s", row, it.VATRate, it.VATAmount.StringFixed(2)),
					)
				}
			} else if it.AmountWithoutVAT.IsPositive() {
				expectedVAT := it.AmountWithoutVAT.Mul(ratePct).Div(hundred).Round(2)
				if expectedVAT.Sub(it.VATAmount).Abs().GreaterThan(vatTol) {
					addWarn(
						SeverityWarn,
						"LINE_VAT_MISMATCH",
						fmt.Sprintf("items[%d].vat_amount", i),
						row,
						fmt.Sprintf("Строка %d: расчётный НДС %s%% от %s = %s, в документе %s",
							row, ratePct.String(), it.AmountWithoutVAT.StringFixed(2), expectedVAT.StringFixed(2), it.VATAmount.StringFixed(2)),
					)
				}
			}
		}

		if it.Confidence > 0 && it.Confidence < 0.7 {
			addWarn(SeverityWarn, "LOW_ITEM_CONFIDENCE", fmt.Sprintf("items[%d]", i), row,
				fmt.Sprintf("Строка %d: низкая уверенность распознавания (%.0f%%)", row, it.Confidence*100))
		}

		sumNoVAT = sumNoVAT.Add(it.AmountWithoutVAT)
		sumVAT = sumVAT.Add(it.VATAmount)
		sumWithVAT = sumWithVAT.Add(it.AmountWithVAT)
	}

	// 4. Проверка арифметики итогов в шапке.
	t := doc.Header.Totals
	if t.TotalWithVAT.IsPositive() && t.AmountWithoutVAT.IsPositive() {
		expectedTotal := t.AmountWithoutVAT.Add(t.VATAmount)
		if expectedTotal.Sub(t.TotalWithVAT).Abs().GreaterThan(pennyTol) {
			addWarn(
				SeverityError,
				"HEADER_TOTAL_MISMATCH",
				"header.totals.total_with_vat",
				0,
				fmt.Sprintf("Шапка: Без НДС (%s) + НДС (%s) = %s ≠ Всего с НДС (%s)",
					t.AmountWithoutVAT.StringFixed(2), t.VATAmount.StringFixed(2),
					expectedTotal.StringFixed(2), t.TotalWithVAT.StringFixed(2)),
			)
		}
	}

	// 5. Сверка итогов шапки с суммой строк ТЧ.
	if len(doc.Items) > 0 {
		if t.AmountWithoutVAT.IsPositive() && sumNoVAT.IsPositive() {
			if t.AmountWithoutVAT.Sub(sumNoVAT).Abs().GreaterThan(pennyTol) {
				addWarn(
					SeverityError,
					"ITEMS_SUM_NO_VAT_MISMATCH",
					"header.totals.amount_without_vat",
					0,
					fmt.Sprintf("Сумма строк без НДС (%s) не сходится с итогом в шапке (%s)",
						sumNoVAT.StringFixed(2), t.AmountWithoutVAT.StringFixed(2)),
				)
			}
		}
		if (sumVAT.IsPositive() || hasExplicitVATRate) && t.VATAmount.Sub(sumVAT).Abs().GreaterThan(pennyTol) {
			addWarn(
				SeverityError,
				"ITEMS_SUM_VAT_MISMATCH",
				"header.totals.vat_amount",
				0,
				fmt.Sprintf("Сумма НДС по строкам (%s) не сходится с итогом НДС в шапке (%s)",
					sumVAT.StringFixed(2), t.VATAmount.StringFixed(2)),
			)
		}
		if t.TotalWithVAT.IsPositive() && sumWithVAT.IsPositive() {
			if t.TotalWithVAT.Sub(sumWithVAT).Abs().GreaterThan(pennyTol) {
				addWarn(
					SeverityError,
					"ITEMS_SUM_TOTAL_MISMATCH",
					"header.totals.total_with_vat",
					0,
					fmt.Sprintf("Сумма строк с НДС (%s) не сходится с итогом в шапке (%s)",
						sumWithVAT.StringFixed(2), t.TotalWithVAT.StringFixed(2)),
				)
			}
		}
	}

	// 6. Качество распознавания.
	if doc.Quality.Confidence > 0 && doc.Quality.Confidence < 0.7 {
		addWarn(SeverityWarn, "LOW_CONFIDENCE", "quality.confidence", 0,
			fmt.Sprintf("Низкая общая уверенность распознавания (%.0f%%) — рекомендуется ручная проверка", doc.Quality.Confidence*100))
	}
	for field, conf := range doc.Quality.FieldConfidence {
		if conf > 0 && conf < 0.7 {
			addWarn(SeverityWarn, "LOW_FIELD_CONFIDENCE", field, 0,
				fmt.Sprintf("Низкая уверенность поля %s (%.0f%%)", field, conf*100))
		}
	}

	// 7. Итоговый статус сверки.
	doc.ValidationStatus = computeStatus(doc.Warnings)
}

func validateParty(prefix, label string, p Counterparty, addWarn func(WarningSeverity, string, string, int, string)) {
	if p.INN != "" {
		if err := ValidateINN(p.INN); err != nil {
			addWarn(SeverityError, "INVALID_INN", prefix+".inn", 0, fmt.Sprintf("Некорректный ИНН (%s): %v", label, err))
		}
	}
	if p.KPP != "" {
		if err := ValidateKPP(p.KPP); err != nil {
			addWarn(SeverityError, "INVALID_KPP", prefix+".kpp", 0, fmt.Sprintf("Некорректный КПП (%s): %v", label, err))
		}
	}
	if p.BIK != "" {
		if err := ValidateBIK(p.BIK); err != nil {
			addWarn(SeverityError, "INVALID_BIK", prefix+".bik", 0, fmt.Sprintf("Некорректный БИК (%s): %v", label, err))
		}
	}
	if p.OGRN != "" {
		if err := ValidateOGRN(p.OGRN); err != nil {
			addWarn(SeverityWarn, "INVALID_OGRN", prefix+".ogrn", 0, fmt.Sprintf("Некорректный ОГРН/ОГРНИП (%s): %v", label, err))
		}
	}
}

func computeStatus(warnings []Warning) ValidationStatus {
	status := StatusOK
	for _, w := range warnings {
		switch w.Severity {
		case SeverityError:
			return StatusErrors
		case SeverityWarn:
			status = StatusWarnings
		}
	}
	return status
}

// ValidateINN проверяет длину (10 или 12 цифр) и контрольные цифры ИНН РФ.
func ValidateINN(inn string) error {
	inn = strings.TrimSpace(inn)
	if len(inn) != 10 && len(inn) != 12 {
		return fmt.Errorf("%q — ожидается 10 или 12 цифр, получено %d", inn, len(inn))
	}
	digits := make([]int, len(inn))
	allZero := true
	for i := 0; i < len(inn); i++ {
		if inn[i] < '0' || inn[i] > '9' {
			return fmt.Errorf("%q — ИНН должен содержать только цифры", inn)
		}
		digits[i] = int(inn[i] - '0')
		if digits[i] != 0 {
			allZero = false
		}
	}
	if allZero {
		return fmt.Errorf("%q — ИНН не может состоять только из нулей", inn)
	}

	if len(digits) == 10 {
		w := []int{2, 4, 10, 3, 5, 9, 4, 6, 8}
		sum := 0
		for i := 0; i < 9; i++ {
			sum += digits[i] * w[i]
		}
		ctrl := (sum % 11) % 10
		if ctrl != digits[9] {
			return fmt.Errorf("%q — неверная контрольная цифра", inn)
		}
		return nil
	}

	w11 := []int{7, 2, 4, 10, 3, 5, 9, 4, 6, 8}
	sum11 := 0
	for i := 0; i < 10; i++ {
		sum11 += digits[i] * w11[i]
	}
	ctrl11 := (sum11 % 11) % 10
	if ctrl11 != digits[10] {
		return fmt.Errorf("%q — неверная 11-я контрольная цифра", inn)
	}

	w12 := []int{3, 7, 2, 4, 10, 3, 5, 9, 4, 6, 8}
	sum12 := 0
	for i := 0; i < 11; i++ {
		sum12 += digits[i] * w12[i]
	}
	ctrl12 := (sum12 % 11) % 10
	if ctrl12 != digits[11] {
		return fmt.Errorf("%q — неверная 12-я контрольная цифра", inn)
	}
	return nil
}

// ValidateKPP проверяет формат КПП (9 символов: 4 цифры + 2 символа [0-9A-Z] + 3 цифры).
func ValidateKPP(kpp string) error {
	kpp = strings.ToUpper(strings.TrimSpace(kpp))
	if !kppRe.MatchString(kpp) {
		return fmt.Errorf("%q — неверный формат КПП (ожидается 9 символов)", kpp)
	}
	return nil
}

// ValidateBIK проверяет формат БИК (9 цифр, начинается с 04).
func ValidateBIK(bik string) error {
	bik = strings.TrimSpace(bik)
	if !bikRe.MatchString(bik) {
		return fmt.Errorf("%q — неверный формат БИК (ожидается 9 цифр, начиная с 04)", bik)
	}
	return nil
}

// ValidateOGRN проверяет длину (13 или 15 цифр) и контрольную цифру ОГРН / ОГРНИП.
func ValidateOGRN(ogrn string) error {
	ogrn = strings.TrimSpace(ogrn)
	if len(ogrn) != 13 && len(ogrn) != 15 {
		return fmt.Errorf("%q — ожидается 13 или 15 цифр, получено %d", ogrn, len(ogrn))
	}
	for i := 0; i < len(ogrn); i++ {
		if ogrn[i] < '0' || ogrn[i] > '9' {
			return fmt.Errorf("%q — ОГРН должен содержать только цифры", ogrn)
		}
	}
	prefixNum, err := strconv.ParseUint(ogrn[:len(ogrn)-1], 10, 64)
	if err != nil {
		return fmt.Errorf("%q — ошибка разбора числа ОГРН", ogrn)
	}
	lastDigit := uint64(ogrn[len(ogrn)-1] - '0')
	mod := uint64(11)
	if len(ogrn) == 15 {
		mod = 13
	}
	if (prefixNum%mod)%10 != lastDigit {
		return fmt.Errorf("%q — неверная контрольная цифра ОГРН", ogrn)
	}
	return nil
}

func parseVATRate(raw string) (rate decimal.Decimal, isNoVAT bool, ok bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return decimal.Zero, false, false
	}
	if strings.Contains(s, "без") || s == "-" || s == "—" {
		return decimal.Zero, true, true
	}
	// Расчётные ставки вроде 20/120 или 10/110 — отдельная формула от суммы с НДС,
	// для них не применяем умножение суммы без НДС на процент напрямую.
	if strings.Contains(s, "/") {
		return decimal.Zero, false, false
	}
	s = strings.TrimSuffix(s, "%")
	s = strings.TrimSpace(s)
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero, false, false
	}
	return d, false, true
}

func requiresLineItems(dt DocType) bool {
	switch dt {
	case DocTypeUPD, DocTypeTORG12, DocTypeInvoiceVAT, DocTypeInvoice, DocTypeAct:
		return true
	default:
		return false
	}
}
