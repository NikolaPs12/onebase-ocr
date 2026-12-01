package dococr

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/ivantit66/onebase/internal/llm"
	"github.com/shopspring/decimal"
)

var (
	labeledINNRe = regexp.MustCompile(`(?i)ИНН(?:/КПП)?\s*[:№]?\s*(\d{10,12})(?:\s*/\s*([0-9A-Za-z]{9}))?`)
	labeledBIKRe = regexp.MustCompile(`(?i)БИК\s*[:№]?\s*(04\d{7})`)
	nonDigitRe   = regexp.MustCompile(`\D+`)
)

// VerifyAgainstText сверяет распознанный документ с исходным текстом (текстовый
// слой PDF или результат 1-го этапа OCR):
//  1. Восстанавливает однозначные артефакты (например, потерянный ведущий '0' у
//     8-значного БИК, если 9-значный БИК присутствует в тексте).
//  2. Проверяет, встречаются ли ключевые реквизиты и суммы в исходном тексте,
//     помечая неподтверждённые поля предупреждением OCR_UNGROUNDED_FIELD.
func VerifyAgainstText(doc *Document, sourceText string) {
	if doc == nil {
		return
	}
	sourceText = strings.TrimSpace(sourceText)
	if sourceText == "" {
		return
	}

	repaired := 0
	compactSource := compactForMatch(sourceText)
	digitsSource := nonDigitRe.ReplaceAllString(sourceText, "")

	// 1. Восстановление потерянного ведущего нуля у БИК (например 44525716 → 044525716).
	repairBIK := func(p *Counterparty) {
		if len(p.BIK) == 8 && strings.HasPrefix(p.BIK, "4") {
			candidate := "0" + p.BIK
			if ValidateBIK(candidate) == nil && strings.Contains(digitsSource, candidate) {
				p.BIK = candidate
				repaired++
			}
		}
	}
	repairBIK(&doc.Header.Seller)
	repairBIK(&doc.Header.Buyer)

	// Если у контрагента в БИК попал 10-значный ИНН, а в тексте есть явный БИК —
	// очищаем ошибочный БИК, чтобы не вводить бухгалтера в заблуждение.
	if len(doc.Header.Seller.BIK) == 10 && doc.Header.Seller.BIK == doc.Header.Seller.INN {
		doc.Header.Seller.BIK = ""
		repaired++
	}
	if len(doc.Header.Buyer.BIK) == 10 && doc.Header.Buyer.BIK == doc.Header.Buyer.INN {
		doc.Header.Buyer.BIK = ""
		repaired++
	}

	// Проверяем явные метки ИНН и БИК из исходного текста для автоисправления,
	// только если текущее поле невалидно/отсутствует, а в тексте есть ровно столько
	// же валидных совпадений и нет конфликта.
	if doc.Header.Seller.INN != "" && ValidateINN(doc.Header.Seller.INN) != nil {
		if !containsDigits(digitsSource, doc.Header.Seller.INN) {
			for _, m := range labeledINNRe.FindAllStringSubmatch(sourceText, -1) {
				if ValidateINN(m[1]) == nil && m[1] != doc.Header.Buyer.INN {
					doc.Header.Seller.INN = m[1]
					if m[2] != "" && doc.Header.Seller.KPP == "" {
						doc.Header.Seller.KPP = strings.ToUpper(m[2])
					}
					repaired++
					break
				}
			}
		}
	}
	if doc.Header.Seller.BIK == "" {
		if m := labeledBIKRe.FindStringSubmatch(sourceText); len(m) == 2 {
			doc.Header.Seller.BIK = m[1]
			repaired++
		}
	}

	// Сначала запускаем основную бухгалтерскую сверку на (возможно исправленном) документе.
	Validate(doc)

	// 2. Проверка заземлённости (grounding) ключевых полей в исходном тексте.
	ungrounded := 0
	addUngrounded := func(field, label, val string) {
		ungrounded++
		doc.Warnings = append(doc.Warnings, Warning{
			Severity: SeverityWarn,
			Code:     "OCR_UNGROUNDED_FIELD",
			Field:    field,
			Message:  fmt.Sprintf("Поле «%s» (%s) не найдено в распознанном тексте документа — возможна галлюцинация модели", label, val),
		})
	}

	if doc.Header.Number != "" && !strings.Contains(compactSource, compactForMatch(doc.Header.Number)) {
		addUngrounded("header.number", "Номер документа", doc.Header.Number)
	}
	if doc.Header.Seller.INN != "" && !containsDigits(digitsSource, doc.Header.Seller.INN) {
		addUngrounded("header.seller.inn", "ИНН продавца", doc.Header.Seller.INN)
	}
	if doc.Header.Buyer.INN != "" && !containsDigits(digitsSource, doc.Header.Buyer.INN) {
		addUngrounded("header.buyer.inn", "ИНН покупателя", doc.Header.Buyer.INN)
	}
	if doc.Header.Seller.BIK != "" && !containsDigits(digitsSource, doc.Header.Seller.BIK) {
		addUngrounded("header.seller.bik", "БИК продавца", doc.Header.Seller.BIK)
	}
	if doc.Header.Buyer.BIK != "" && !containsDigits(digitsSource, doc.Header.Buyer.BIK) {
		addUngrounded("header.buyer.bik", "БИК покупателя", doc.Header.Buyer.BIK)
	}
	if doc.Header.Totals.TotalWithVAT.IsPositive() && !amountInText(sourceText, doc.Header.Totals.TotalWithVAT) {
		addUngrounded("header.totals.total_with_vat", "Всего с НДС", doc.Header.Totals.TotalWithVAT.StringFixed(2))
	}

	doc.ValidationStatus = computeStatus(doc.Warnings)

	if doc.Quality.Verify == nil {
		doc.Quality.Verify = &VerifyMeta{}
	}
	doc.Quality.Verify.Checked = true
	if doc.Quality.Verify.Method == "" {
		doc.Quality.Verify.Method = "source_text"
	}
	doc.Quality.Verify.UngroundedFields = ungrounded
	doc.Quality.Verify.RepairedFields += repaired
}

// VerifyDocument выполняет повторный запрос к LLM/OCR для исправления ошибок сверки
// и неподтверждённых полей. Принимает исправленную версию только если она не
// ухудшает качество (меньше ошибок/неподтверждённых полей).
func (r *Recognizer) VerifyDocument(ctx context.Context, doc *Document, filename string, data []byte, sourceText string) (*Document, error) {
	if r == nil || r.client == nil || doc == nil {
		return doc, nil
	}
	if !needsVerification(doc) {
		if doc.Quality.Verify == nil {
			doc.Quality.Verify = &VerifyMeta{Checked: true, Method: "source_text"}
		}
		return doc, nil
	}

	beforeScore := docIssueScore(doc)
	mime := mimeByExt(filename)
	useVision := len(data) > 0 && mime != "" && doc.Quality.Mode != ModePDFText

	prompt := buildVerifyPrompt(doc, sourceText)
	var parts []llm.Part
	task := r.opts.TextTask
	if task == "" {
		if r.opts.TwoStageOCR || doc.Quality.Mode == ModePDFText {
			task = llm.TaskAnalysis
		} else {
			task = r.opts.Task
		}
	}

	if useVision && !r.opts.TwoStageOCR {
		task = r.opts.Task
		b64 := base64.StdEncoding.EncodeToString(data)
		parts = []llm.Part{
			llm.TextPart(prompt),
			llm.ImagePart(b64, mime),
		}
	} else {
		parts = []llm.Part{llm.TextPart(prompt)}
	}

	req := llm.ChatRequest{
		System:      systemPrompt,
		Messages:    []llm.Message{{Role: llm.RoleUser, Parts: parts}},
		Temperature: 0,
		MaxTokens:   r.opts.MaxTokens,
		JSON:        true,
	}

	resp, err := r.client.Run(ctx, task, req)
	doc.Quality.InputTokens += resp.InputTokens
	doc.Quality.OutputTokens += resp.OutputTokens
	if err != nil {
		markVerifyAttempt(doc, false, "ошибка перепроверки: "+safeVerifyError(err))
		return doc, nil
	}

	cand, err := ParseLLMResponse(resp.Text)
	if err != nil {
		markVerifyAttempt(doc, false, "перепроверка вернула некорректный JSON")
		return doc, nil
	}

	cand.Quality = doc.Quality
	if doc.Quality.Verify != nil {
		vCopy := *doc.Quality.Verify
		cand.Quality.Verify = &vCopy
	}
	if sourceText != "" {
		VerifyAgainstText(cand, sourceText)
	} else {
		Validate(cand)
	}

	afterScore := docIssueScore(cand)
	if afterScore < beforeScore {
		if cand.Quality.Verify == nil {
			cand.Quality.Verify = &VerifyMeta{}
		}
		cand.Quality.Verify.Checked = true
		cand.Quality.Verify.Attempted = true
		cand.Quality.Verify.Improved = true
		if cand.Quality.Verify.Method == "source_text" {
			cand.Quality.Verify.Method = "source_text+ocr_recheck"
		} else {
			cand.Quality.Verify.Method = "ocr_recheck"
		}
		cand.Quality.Verify.Notes = fmt.Sprintf("перепроверка сократила замечания (%d → %d)", beforeScore, afterScore)
		return cand, nil
	}

	markVerifyAttempt(doc, false, "повторная перепроверка не улучшила результат")
	return doc, nil
}

func markVerifyAttempt(doc *Document, improved bool, note string) {
	if doc.Quality.Verify == nil {
		doc.Quality.Verify = &VerifyMeta{}
	}
	doc.Quality.Verify.Checked = true
	doc.Quality.Verify.Attempted = true
	doc.Quality.Verify.Improved = improved
	if doc.Quality.Verify.Method == "source_text" {
		doc.Quality.Verify.Method = "source_text+ocr_recheck"
	} else if doc.Quality.Verify.Method == "" {
		doc.Quality.Verify.Method = "ocr_recheck"
	}
	doc.Quality.Verify.Notes = note
}

func needsVerification(doc *Document) bool {
	if doc.ValidationStatus != StatusOK {
		return true
	}
	if doc.Quality.Verify != nil && doc.Quality.Verify.UngroundedFields > 0 {
		return true
	}
	return false
}

func docIssueScore(doc *Document) int {
	score := 0
	for _, w := range doc.Warnings {
		switch w.Severity {
		case SeverityError:
			score += 10
		case SeverityWarn:
			score += 3
		default:
			score++
		}
	}
	return score
}

func buildVerifyPrompt(doc *Document, sourceText string) string {
	curJSON, _ := json.MarshalIndent(doc, "", "  ")
	var sb strings.Builder
	sb.WriteString("Перепроверь и исправь распознанные данные первичного документа.\n")
	sb.WriteString("При первичной проверке обнаружены следующие замечания сверки и неподтверждённые поля:\n")
	for _, w := range doc.Warnings {
		fmt.Fprintf(&sb, "- [%s] %s (%s): %s\n", w.Severity, w.Code, w.Field, w.Message)
	}
	if strings.TrimSpace(sourceText) != "" {
		sb.WriteString("\nИсходный текст документа (OCR/PDF):\n")
		sb.WriteString(sourceText)
		sb.WriteByte('\n')
	}
	sb.WriteString("\nТекущий JSON (исправь неточные реквизиты, суммы, количества и цены строго по документу):\n")
	sb.Write(curJSON)
	sb.WriteString("\n\nВерни исправленный строгий JSON по той же схеме.")
	return sb.String()
}

func compactForMatch(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'а' && r <= 'я') || r == 'ё' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func containsDigits(digitsSource, target string) bool {
	t := digitsOnly(target)
	if t == "" {
		return true
	}
	return strings.Contains(digitsSource, t)
}

func amountInText(sourceText string, d decimal.Decimal) bool {
	digitsSource := nonDigitRe.ReplaceAllString(sourceText, "")
	// Проверяем целую часть и представление с копейками (без разделителей).
	fixedDigits := digitsOnly(d.StringFixed(2))
	intDigits := digitsOnly(d.Truncate(0).String())
	return strings.Contains(digitsSource, fixedDigits) ||
		(intDigits != "" && strings.Contains(digitsSource, intDigits))
}

func safeVerifyError(err error) string {
	var apiErr *llm.APIError
	if errors.As(err, &apiErr) {
		return fmt.Sprintf("сервис %s вернул HTTP %d", apiErr.Provider, apiErr.StatusCode)
	}
	return llm.SafeErr(err)
}
