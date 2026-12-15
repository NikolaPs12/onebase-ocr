package dococr

import (
	"fmt"
	"regexp"
	"sort"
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

// Validate выполняет бухгалтерскую, арифметическую и реквизитную сверку документа
// с учётом профиля из doc.Quality.Profile (или автоопределения для документов РМ).
// При расхождениях не возвращает ошибку, а заполняет Warnings и ValidationStatus.
func Validate(doc *Document) {
	if doc == nil {
		return
	}
	ValidateWithProfile(doc, doc.Quality.Profile)
}

// ValidateWithProfile выполняет сверку документа по правилам указанного профиля ("ru", "md", "auto").
func ValidateWithProfile(doc *Document, profile string) {
	if doc == nil {
		return
	}
	if strings.TrimSpace(profile) != "" && doc.Quality.Profile == "" {
		doc.Quality.Profile = normalizeProfileOrDefault(profile)
	}
	partyProfile := resolveEffectivePartyProfile(doc, profile)
	strictCurrencyProfile := strings.EqualFold(strings.TrimSpace(profile), ProfileMD) ||
		strings.EqualFold(strings.TrimSpace(profile), ProfileAuto) ||
		strings.EqualFold(strings.TrimSpace(doc.Quality.Profile), ProfileMD) ||
		strings.EqualFold(strings.TrimSpace(doc.Quality.Profile), ProfileAuto)

	// Сбрасываем старые расчётные предупреждения перед повторной проверкой,
	// сохраняя предупреждения от модели и системные предупреждения этапа OCR/парсинга.
	var preservedWarnings []Warning
	for _, w := range doc.Warnings {
		if strings.HasPrefix(w.Code, "MODEL_") || w.Code == "" ||
			w.Code == "PDF_PAGES_TRUNCATED" || w.Code == "LLM_OUTPUT_TRUNCATED" ||
			w.Code == "PDF_PAGES_UNPROCESSED" || w.Code == "MIXED_PDF_SCANNED_PAGES_SKIPPED" ||
			strings.HasPrefix(w.Code, "PARSE_") {
			if w.Code == "" {
				w.Code = "MODEL_NOTE"
			}
			preservedWarnings = append(preservedWarnings, w)
		}
	}
	doc.Warnings = preservedWarnings
	for i := range doc.Items {
		doc.Items[i].Warnings = nil
	}
	for _, w := range preservedWarnings {
		if w.Row > 0 && w.Row <= len(doc.Items) {
			doc.Items[w.Row-1].Warnings = append(doc.Items[w.Row-1].Warnings, w)
		}
	}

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

	// 2. Реквизиты продавца и покупателя + проверка валюты.
	if strictCurrencyProfile && isUnknownCurrency(doc.Header.Currency) {
		addWarn(SeverityWarn, "MISSING_CURRENCY", "header.currency", 0, "Не определена валюта документа — требуется ручная проверка")
	}
	if doc.Header.Seller.Name == "" && doc.Header.DocType != DocTypeRequisition {
		addWarn(SeverityWarn, "MISSING_SELLER", "header.seller.name", 0, "Не распознано наименование продавца/поставщика")
	}
	pmrContext := hasPMRFiscalContext(doc, "")
	validatePartyWithContext("header.seller", "продавец", doc.Header.Seller, partyProfile, pmrContext, addWarn)
	validatePartyWithContext("header.buyer", "покупатель", doc.Header.Buyer, partyProfile, pmrContext, addWarn)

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
		row := i + 1

		if strings.TrimSpace(it.Name) == "" {
			addWarn(SeverityWarn, "EMPTY_ITEM_NAME", fmt.Sprintf("items[%d].name", i), row, fmt.Sprintf("Строка %d: пустое наименование товара/услуги", row))
		}

		if it.Origin(FieldQuantity) == OriginMissing {
			addWarn(
				SeverityWarn,
				"MISSING_REQUIRED_NUMBER",
				fmt.Sprintf("items[%d].quantity", i),
				row,
				fmt.Sprintf("Строка %d: не распознано обязательное числовое поле «Количество»", row),
			)
		}
		if it.Origin(FieldPrice) == OriginMissing {
			addWarn(
				SeverityWarn,
				"MISSING_REQUIRED_NUMBER",
				fmt.Sprintf("items[%d].price", i),
				row,
				fmt.Sprintf("Строка %d: не распознано обязательное числовое поле «Цена»", row),
			)
		}
		if it.Origin(FieldAmountWithVAT) == OriginMissing && it.Origin(FieldAmountWithoutVAT) == OriginMissing {
			addWarn(
				SeverityWarn,
				"MISSING_REQUIRED_NUMBER",
				fmt.Sprintf("items[%d].amount_with_vat", i),
				row,
				fmt.Sprintf("Строка %d: не распознана итоговая сумма строки (отсутствуют «Сумма с НДС» и «Сумма без НДС»)", row),
			)
		}

		// Проверка Количество * Цена.
		qtyKnown := it.Quantity.IsPositive() || it.Origin(FieldQuantity) == OriginParsed
		priceKnown := it.Price.IsPositive() || it.Origin(FieldPrice) == OriginParsed
		if qtyKnown && priceKnown {
			calc := it.Quantity.Mul(it.Price).Round(2)
			hasNoVAT := it.AmountWithoutVAT.IsPositive() || it.Origin(FieldAmountWithoutVAT) == OriginParsed
			hasWithVAT := it.AmountWithVAT.IsPositive() || it.Origin(FieldAmountWithVAT) == OriginParsed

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
		withVATKnown := it.AmountWithVAT.IsPositive() || it.Origin(FieldAmountWithVAT) == OriginParsed
		noVATKnown := it.AmountWithoutVAT.IsPositive() || it.Origin(FieldAmountWithoutVAT) == OriginParsed
		if withVATKnown && noVATKnown {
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

		// Проверка ставки НДС (включая 5%, 7%, 22% и расчётные ставки 5/105, 7/107, 10/110, 20/120, 22/122).
		if ratePct, isNoVAT, isFrac, denom, ok := parseVATRateDetailed(it.VATRate); ok {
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
			} else if isFrac && denom.IsPositive() {
				if it.AmountWithVAT.IsPositive() {
					expectedVAT := it.AmountWithVAT.Mul(ratePct).Div(denom).Round(2)
					if expectedVAT.Sub(it.VATAmount).Abs().GreaterThan(vatTol) {
						addWarn(
							SeverityWarn,
							"LINE_VAT_MISMATCH",
							fmt.Sprintf("items[%d].vat_amount", i),
							row,
							fmt.Sprintf("Строка %d: расчётный НДС %s от %s = %s, в документе %s",
								row, it.VATRate, it.AmountWithVAT.StringFixed(2), expectedVAT.StringFixed(2), it.VATAmount.StringFixed(2)),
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
							fmt.Sprintf("Строка %d: расчётный НДС %s от базы %s = %s, в документе %s",
								row, it.VATRate, it.AmountWithoutVAT.StringFixed(2), expectedVAT.StringFixed(2), it.VATAmount.StringFixed(2)),
						)
					}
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

	// 4. Проверка обязательности и арифметики итогов в шапке.
	t := doc.Header.Totals
	if t.Origin(FieldTotalWithVAT) == OriginMissing {
		addWarn(
			SeverityWarn,
			"MISSING_REQUIRED_NUMBER",
			"header.totals.total_with_vat",
			0,
			"Не распознана итоговая сумма документа «Всего с НДС»",
		)
	}
	totalKnown := t.TotalWithVAT.IsPositive() || t.Origin(FieldTotalWithVAT) == OriginParsed || t.Origin(FieldTotalWithVAT) == OriginComputed
	noVATTotalKnown := t.AmountWithoutVAT.IsPositive() || t.Origin(FieldAmountWithoutVAT) == OriginParsed || t.Origin(FieldAmountWithoutVAT) == OriginComputed
	if totalKnown && noVATTotalKnown {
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
		if (t.AmountWithoutVAT.IsPositive() || t.Origin(FieldAmountWithoutVAT) == OriginParsed) && sumNoVAT.IsPositive() {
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
		if (t.TotalWithVAT.IsPositive() || t.Origin(FieldTotalWithVAT) == OriginParsed) && sumWithVAT.IsPositive() {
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
	if len(doc.Quality.FailedPages) > 0 || len(doc.Quality.SkippedPages) > 0 {
		hasUnprocessedWarn := false
		for _, w := range doc.Warnings {
			if w.Code == "PDF_PAGES_UNPROCESSED" || w.Code == "MIXED_PDF_SCANNED_PAGES_SKIPPED" {
				hasUnprocessedWarn = true
				break
			}
		}
		if !hasUnprocessedWarn {
			unproc := mergeUniqueSortedInts(doc.Quality.FailedPages, doc.Quality.SkippedPages)
			addWarn(SeverityWarn, "PDF_PAGES_UNPROCESSED", "quality.page_count", 0,
				fmt.Sprintf("Часть страниц PDF не была распознана (страницы: %s) — требуется ручная проверка", formatIntList(unproc)))
		}
	}

	// 7. Итоговый статус сверки.
	doc.ValidationStatus = computeStatus(doc.Warnings)
}

func mergeUniqueSortedInts(groups ...[]int) []int {
	seen := make(map[int]bool)
	var out []int
	for _, g := range groups {
		for _, n := range g {
			if n > 0 && !seen[n] {
				seen[n] = true
				out = append(out, n)
			}
		}
	}
	sort.Ints(out)
	return out
}

func formatIntList(nums []int) string {
	if len(nums) == 0 {
		return ""
	}
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = strconv.Itoa(n)
	}
	return strings.Join(parts, ", ")
}

func validateParty(prefix, label string, p Counterparty, addWarn func(WarningSeverity, string, string, int, string)) {
	validatePartyWithProfile(prefix, label, p, ProfileRU, addWarn)
}

func validatePartyWithProfile(prefix, label string, p Counterparty, profile string, addWarn func(WarningSeverity, string, string, int, string)) {
	validatePartyWithContext(prefix, label, p, profile, false, addWarn)
}

func validatePartyWithContext(prefix, label string, p Counterparty, profile string, pmrContext bool, addWarn func(WarningSeverity, string, string, int, string)) {
	innValidRUOrPMR := func(inn string) error {
		err := ValidateINN(inn)
		if err != nil && pmrContext && ValidatePMRFiscalCode(inn) == nil {
			return nil
		}
		return err
	}
	switch profile {
	case ProfileMD:
		if p.INN != "" {
			if err := ValidateIDNO(p.INN); err != nil {
				if !pmrContext || ValidatePMRFiscalCode(p.INN) != nil {
					addWarn(SeverityError, "INVALID_INN", prefix+".inn", 0, fmt.Sprintf("Некорректный IDNO / фискальный код (%s): %v", label, err))
				}
			}
		}
		if p.Account != "" {
			if err := ValidateMDIBAN(p.Account); err != nil {
				if !pmrContext || len(digitsOnly(p.Account)) < 16 {
					addWarn(SeverityError, "INVALID_ACCOUNT", prefix+".account", 0, fmt.Sprintf("Некорректный IBAN (%s): %v", label, err))
				}
			}
		}
		if p.BIK != "" {
			if err := ValidateBICSwift(p.BIK); err != nil {
				if errRU := ValidateBIK(p.BIK); errRU != nil {
					addWarn(SeverityError, "INVALID_BIK", prefix+".bik", 0, fmt.Sprintf("Некорректный BIC/SWIFT (%s): %v", label, err))
				}
			}
		}
		return

	case ProfileAuto:
		if p.INN != "" {
			if innValidRUOrPMR(p.INN) != nil && ValidateIDNO(p.INN) != nil {
				addWarn(SeverityError, "INVALID_INN", prefix+".inn", 0, fmt.Sprintf("Некорректный ИНН/IDNO (%s): %q", label, p.INN))
			}
		}
		if p.KPP != "" {
			if err := ValidateKPP(p.KPP); err != nil {
				addWarn(SeverityError, "INVALID_KPP", prefix+".kpp", 0, fmt.Sprintf("Некорректный КПП (%s): %v", label, err))
			}
		}
		if p.Account != "" && IsIBANFormat(p.Account) {
			if err := ValidateIBANMod97(p.Account); err != nil {
				addWarn(SeverityError, "INVALID_ACCOUNT", prefix+".account", 0, fmt.Sprintf("Некорректный IBAN (%s): %v", label, err))
			}
		}
		if p.BIK != "" {
			if ValidateBIK(p.BIK) != nil && ValidateBICSwift(p.BIK) != nil {
				addWarn(SeverityError, "INVALID_BIK", prefix+".bik", 0, fmt.Sprintf("Некорректный БИК/BIC (%s): %q", label, p.BIK))
			}
		}
		return
	}

	if p.INN != "" {
		if err := innValidRUOrPMR(p.INN); err != nil {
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
	r, noVAT, isFrac, _, parsedOK := parseVATRateDetailed(raw)
	if !parsedOK || isFrac {
		return decimal.Zero, false, false
	}
	return r, noVAT, true
}

func parseVATRateDetailed(raw string) (rate decimal.Decimal, isNoVAT bool, isFractional bool, denom decimal.Decimal, ok bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return decimal.Zero, false, false, decimal.Zero, false
	}
	if strings.Contains(s, "без") || strings.Contains(s, "fără") || strings.Contains(s, "fara") ||
		strings.Contains(s, "scutit") || strings.Contains(s, "neimpozabil") || s == "-" || s == "—" {
		return decimal.Zero, true, false, decimal.Zero, true
	}
	s = strings.TrimSuffix(s, "%")
	s = strings.TrimSpace(s)
	if parts := strings.Split(s, "/"); len(parts) == 2 {
		num, err1 := decimal.NewFromString(strings.TrimSpace(parts[0]))
		den, err2 := decimal.NewFromString(strings.TrimSpace(parts[1]))
		if err1 == nil && err2 == nil && num.IsPositive() && den.GreaterThan(num) {
			return num, false, true, den, true
		}
		return decimal.Zero, false, false, decimal.Zero, false
	}
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero, false, false, decimal.Zero, false
	}
	return d, false, false, decimal.NewFromInt(100), true
}

func requiresLineItems(dt DocType) bool {
	switch dt {
	case DocTypeUPD, DocTypeTORG12, DocTypeInvoiceVAT, DocTypeFiscalInvoice,
		DocTypeIncomingWaybill, DocTypeOutgoingWaybill, DocTypeRequisition,
		DocTypeInvoice, DocTypeAct:
		return true
	default:
		return false
	}
}
