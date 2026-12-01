package dococr

import (
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"

	"github.com/shopspring/decimal"
)

// ParseDocumentText выполняет детерминированный алгоритмический разбор сырого текста
// (вывода OCR-модели, текстового слоя PDF, XLSX, DOCX, CSV, TXT и др.) в структуру Document
// без вызова второй языковой модели.
func ParseDocumentText(filename, rawText string) *Document {
	tables, plainLines := parseStructuredContent(rawText)
	plainText := strings.Join(plainLines, "\n")

	doc := &Document{
		Header: Header{
			DocType:  detectAlgoDocType(plainText, filename),
			Currency: detectAlgoCurrency(plainText),
		},
		Quality: QualityMeta{
			SourceFile: filename,
			PageCount:  1,
			Mode:       ModeAlgo,
			Model:      "algorithm",
			Confidence: 0.85,
		},
	}

	doc.Header.Number, doc.Header.Date = extractAlgoNumberAndDate(plainLines, tables)
	doc.Header.Contract = extractAlgoContract(plainLines)
	doc.Header.Seller, doc.Header.Buyer = extractAlgoCounterparties(plainLines, tables)

	items, tableTotals := extractAlgoItems(tables, plainLines)
	doc.Items = items

	totals := extractAlgoTotals(plainLines, tables, tableTotals, items)
	doc.Header.Totals = totals

	return doc
}

// ── 1. Извлечение таблиц (HTML / Markdown / TSV / CSV) и чистого текста ────

var (
	reHTMLTableOpen  = regexp.MustCompile(`(?is)<table\b[^>]*>`)
	reHTMLTableClose = regexp.MustCompile(`(?is)</table>`)
	reHTMLRow        = regexp.MustCompile(`(?is)<tr\b[^>]*>(.*?)</tr>`)
	reHTMLRowOpen    = regexp.MustCompile(`(?is)<tr\b[^>]*>`)
	reHTMLCell       = regexp.MustCompile(`(?is)<t[hd]\b([^>]*)>(.*?)</t[hd]>`)
	reColspan        = regexp.MustCompile(`(?i)colspan\s*=\s*["']?(\d+)`)
	reRowspan        = regexp.MustCompile(`(?i)rowspan\s*=\s*["']?(\d+)`)
	reHTMLBr         = regexp.MustCompile(`(?is)<br\s*/?>|</p>|</div>`)
	reHTMLTag        = regexp.MustCompile(`(?is)<[^>]+>`)
	reMultiSpace     = regexp.MustCompile(`[ \t\f\v]+`)
	reMDSepRow       = regexp.MustCompile(`^\s*\|?[\s:\-|\+]+$`)
)

type htmlChunk struct {
	text    string
	isTable bool
}

// splitHTMLTableChunks разбивает текст на фрагменты вне <table> и сами таблицы <table>...</table>,
// корректно обрабатывая как закрытые таблицы, так и смешанные незакрытые теги <table> на оборванном хвосте.
func splitHTMLTableChunks(src string) []htmlChunk {
	var chunks []htmlChunk
	pos := 0
	for pos < len(src) {
		openLoc := reHTMLTableOpen.FindStringIndex(src[pos:])
		if openLoc == nil {
			if rest := src[pos:]; rest != "" {
				chunks = append(chunks, htmlChunk{text: rest, isTable: false})
			}
			break
		}
		absOpenStart := pos + openLoc[0]
		absOpenEnd := pos + openLoc[1]
		if absOpenStart > pos {
			chunks = append(chunks, htmlChunk{text: src[pos:absOpenStart], isTable: false})
		}

		// Ищем ближайший </table>, но не перешагиваем в следующий <table...>.
		tail := src[absOpenEnd:]
		closeLoc := reHTMLTableClose.FindStringIndex(tail)
		nextOpenLoc := reHTMLTableOpen.FindStringIndex(tail)

		switch {
		case closeLoc != nil && (nextOpenLoc == nil || closeLoc[0] < nextOpenLoc[0]):
			inner := tail[:closeLoc[0]]
			chunks = append(chunks, htmlChunk{text: inner, isTable: true})
			pos = absOpenEnd + closeLoc[1]
		case nextOpenLoc != nil:
			inner := tail[:nextOpenLoc[0]]
			chunks = append(chunks, htmlChunk{text: inner, isTable: true})
			pos = absOpenEnd + nextOpenLoc[0]
		default:
			chunks = append(chunks, htmlChunk{text: tail, isTable: true})
			pos = len(src)
		}
	}
	return chunks
}

func parseStructuredContent(raw string) (tables [][][]string, plainLines []string) {
	src := strings.ReplaceAll(raw, "\r\n", "\n")
	src = strings.ReplaceAll(src, "\r", "\n")

	var fromHTMLTable []bool
	appendPlain := func(text string, fromTbl bool) {
		for _, line := range strings.Split(text, "\n") {
			if t := strings.TrimSpace(line); t != "" {
				plainLines = append(plainLines, t)
				fromHTMLTable = append(fromHTMLTable, fromTbl)
			}
		}
	}

	// 1) HTML-таблицы (поддержка нескольких <table>, смешанных закрытых и незакрытых <table>, а также одиночных <tr>).
	if reHTMLTableOpen.MatchString(src) {
		chunks := splitHTMLTableChunks(src)
		for _, ch := range chunks {
			if ch.isTable {
				tbl := parseHTMLTable(ch.text)
				if len(tbl) > 0 {
					tables = append(tables, tbl)
				}
				var sb strings.Builder
				for _, row := range tbl {
					sb.WriteString(strings.Join(row, "\t"))
					sb.WriteByte('\n')
				}
				appendPlain(sb.String(), true)
				continue
			}

			// Вне <table> всё ещё могут встретиться свободные <tr>...</tr>.
			if reHTMLRow.MatchString(ch.text) {
				tbl := parseHTMLTable(ch.text)
				if len(tbl) > 0 {
					tables = append(tables, tbl)
				}
				plainHTML := reHTMLRow.ReplaceAllStringFunc(ch.text, func(rowHTML string) string {
					sub := parseHTMLTable(rowHTML)
					if len(sub) == 0 {
						return "\n"
					}
					return "\n" + strings.Join(sub[0], "\t") + "\n"
				})
				appendPlain(stripHTMLToText(plainHTML), true)
			} else {
				cleaned := ch.text
				if strings.Contains(cleaned, "<") && strings.Contains(cleaned, ">") {
					cleaned = stripHTMLToText(cleaned)
				}
				appendPlain(cleaned, false)
			}
		}
	} else if reHTMLRow.MatchString(src) {
		tbl := parseHTMLTable(src)
		if len(tbl) > 0 {
			tables = append(tables, tbl)
		}
		plainHTML := reHTMLRow.ReplaceAllStringFunc(src, func(rowHTML string) string {
			sub := parseHTMLTable(rowHTML)
			if len(sub) == 0 {
				return "\n"
			}
			return "\n" + strings.Join(sub[0], "\t") + "\n"
		})
		appendPlain(stripHTMLToText(plainHTML), true)
	} else {
		cleaned := src
		if strings.Contains(cleaned, "<") && strings.Contains(cleaned, ">") {
			cleaned = stripHTMLToText(cleaned)
		}
		appendPlain(cleaned, false)
	}

	usedLine := make([]bool, len(plainLines))
	for i, fromTbl := range fromHTMLTable {
		if fromTbl {
			usedLine[i] = true
		}
	}

	// 2) Markdown-таблицы (| a | b | c |) — только по строкам вне HTML-таблиц.
	var mdCur [][]string
	var mdLineIdxs []int
	flushMD := func() {
		if len(mdCur) >= 2 {
			tables = append(tables, mdCur)
			for _, idx := range mdLineIdxs {
				usedLine[idx] = true
			}
		}
		mdCur = nil
		mdLineIdxs = nil
	}
	for i, line := range plainLines {
		if usedLine[i] {
			flushMD()
			continue
		}
		if strings.Count(line, "|") >= 2 {
			if reMDSepRow.MatchString(line) {
				mdLineIdxs = append(mdLineIdxs, i)
				continue
			}
			cells := splitMarkdownRow(line)
			if len(cells) >= 2 {
				mdCur = append(mdCur, cells)
				mdLineIdxs = append(mdLineIdxs, i)
				continue
			}
		}
		flushMD()
	}
	flushMD()

	// 3) Таблицы с табуляцией (\t) или точкой с запятой (CSV `;`).
	for _, sep := range []string{"\t", ";"} {
		var cur [][]string
		var curIdxs []int
		flush := func() {
			if len(cur) >= 2 {
				tables = append(tables, cur)
				for _, idx := range curIdxs {
					usedLine[idx] = true
				}
			}
			cur = nil
			curIdxs = nil
		}
		for i, line := range plainLines {
			if usedLine[i] {
				flush()
				continue
			}
			if strings.Count(line, sep) >= 2 {
				rawCells := strings.Split(line, sep)
				cells := make([]string, len(rawCells))
				for ci, c := range rawCells {
					cells[ci] = strings.TrimSpace(strings.Trim(c, `"`))
				}
				cur = append(cur, cells)
				curIdxs = append(curIdxs, i)
			} else {
				flush()
			}
		}
		flush()
	}

	return tables, plainLines
}

func extractHTMLRowBodies(inner string) []string {
	var bodies []string
	pos := 0
	for pos < len(inner) {
		openLoc := reHTMLRowOpen.FindStringIndex(inner[pos:])
		if openLoc == nil {
			break
		}
		absEnd := pos + openLoc[1]
		tail := inner[absEnd:]
		closeIdx := strings.Index(strings.ToLower(tail), "</tr>")
		nextOpen := reHTMLRowOpen.FindStringIndex(tail)
		switch {
		case closeIdx >= 0 && (nextOpen == nil || closeIdx < nextOpen[0]):
			bodies = append(bodies, tail[:closeIdx])
			pos = absEnd + closeIdx + len("</tr>")
		case nextOpen != nil:
			bodies = append(bodies, tail[:nextOpen[0]])
			pos = absEnd + nextOpen[0]
		default:
			if strings.TrimSpace(tail) != "" {
				bodies = append(bodies, tail)
			}
			pos = len(inner)
		}
	}
	return bodies
}

func parseHTMLTable(inner string) [][]string {
	rawRowBodies := extractHTMLRowBodies(inner)
	if len(rawRowBodies) == 0 {
		return nil
	}

	// Поддерживаем и colspan, и rowspan (УПД / ТОРГ-12 от glm-ocr почти всегда используют rowspan в шапке).
	type spanCell struct {
		text string
		left int
	}
	activeRowspans := make(map[int]spanCell)
	var rows [][]string

	for _, rowBody := range rawRowBodies {
		var row []string
		col := 0

		fillCarried := func() {
			for {
				sc, ok := activeRowspans[col]
				if !ok || sc.left <= 0 {
					break
				}
				row = append(row, sc.text)
				sc.left--
				if sc.left <= 0 {
					delete(activeRowspans, col)
				} else {
					activeRowspans[col] = sc
				}
				col++
			}
		}

		for _, cm := range reHTMLCell.FindAllStringSubmatch(rowBody, -1) {
			fillCarried()
			attrs, body := cm[1], cm[2]
			val := cleanCellText(stripHTMLToText(body))

			cspan := 1
			if cs := reColspan.FindStringSubmatch(attrs); len(cs) == 2 {
				if n, err := strconv.Atoi(cs[1]); err == nil && n > 1 && n <= 20 {
					cspan = n
				}
			}
			rspan := 1
			if rs := reRowspan.FindStringSubmatch(attrs); len(rs) == 2 {
				if n, err := strconv.Atoi(rs[1]); err == nil && n > 1 && n <= 20 {
					rspan = n
				}
			}

			for k := 0; k < cspan; k++ {
				cellText := ""
				if k == 0 {
					cellText = val
				}
				row = append(row, cellText)
				if rspan > 1 {
					activeRowspans[col] = spanCell{text: cellText, left: rspan - 1}
				}
				col++
			}
		}
		fillCarried()
		if len(row) > 0 {
			rows = append(rows, row)
		}
	}
	return rows
}

func stripHTMLToText(s string) string {
	s = reHTMLBr.ReplaceAllString(s, "\n")
	s = reHTMLTag.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	return s
}

func cleanCellText(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = reMultiSpace.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func splitMarkdownRow(line string) []string {
	s := strings.TrimSpace(line)
	s = strings.TrimPrefix(s, "|")
	s = strings.TrimSuffix(s, "|")
	parts := strings.Split(s, "|")
	out := make([]string, len(parts))
	for i, p := range parts {
		out[i] = strings.TrimSpace(p)
	}
	return out
}

// ── 2. Тип документа, номер, дата, валюта, договор ─────────────────────────

func detectAlgoDocType(text, filename string) DocType {
	low := strings.ToLower(text)
	switch {
	case strings.Contains(low, "универсальный передаточный документ") ||
		regexp.MustCompile(`(?i)(^|\s)упд(\s|№|$)`).MatchString(low):
		return DocTypeUPD
	case strings.Contains(low, "торг-12") || strings.Contains(low, "товарная накладная"):
		return DocTypeTORG12
	case strings.Contains(low, "счет-фактура") || strings.Contains(low, "счёт-фактура"):
		return DocTypeInvoiceVAT
	case strings.Contains(low, "счет на оплату") || strings.Contains(low, "счёт на оплату") ||
		regexp.MustCompile(`(?i)сч[её]т\s*(?:№|n|no|#)`).MatchString(low):
		return DocTypeInvoice
	case strings.Contains(low, "платежное поручение") || strings.Contains(low, "платёжное поручение"):
		return DocTypePaymentOrder
	case strings.Contains(low, "кассовый чек") || (strings.Contains(low, "ккт") && strings.Contains(low, "фн")):
		return DocTypeCashReceipt
	case regexp.MustCompile(`(?i)(^|\s)акт\s*(?:№|выполненных|оказанных|приема|приёма|сдачи)`).MatchString(low):
		return DocTypeAct
	}
	lowName := strings.ToLower(filename)
	switch {
	case strings.Contains(lowName, "upd") || strings.Contains(lowName, "упд"):
		return DocTypeUPD
	case strings.Contains(lowName, "torg") || strings.Contains(lowName, "торг"):
		return DocTypeTORG12
	case strings.Contains(lowName, "schet") || strings.Contains(lowName, "invoice") || strings.Contains(lowName, "счет"):
		return DocTypeInvoice
	case strings.Contains(lowName, "act") || strings.Contains(lowName, "акт"):
		return DocTypeAct
	}
	return DocTypeOther
}

func detectAlgoCurrency(text string) string {
	low := strings.ToLower(text)
	switch {
	case strings.Contains(low, "руб") || strings.Contains(text, "₽") || strings.Contains(low, "rub") || strings.Contains(low, "643"):
		return "RUB"
	case strings.Contains(low, "usd") || strings.Contains(text, "$"):
		return "USD"
	case strings.Contains(low, "eur") || strings.Contains(text, "€"):
		return "EUR"
	case strings.Contains(low, "kzt") || strings.Contains(low, "тенге"):
		return "KZT"
	case strings.Contains(low, "byn"):
		return "BYN"
	default:
		return "RUB"
	}
}

var (
	reDocNumDate    = regexp.MustCompile(`(?i)(?:сч[её]т(?:-фактура|\s+на\s+оплату)?|упд|накладная|акт|документ|поручение)?\s*(?:№|N|No\.?|#)\s*([A-Za-zА-Яа-я0-9][A-Za-zА-Яа-я0-9\-/\.]{0,24})\s+от\s+[«"']?(\d{1,2}[\./\-]\d{1,2}[\./\-]\d{2,4}|\d{4}-\d{2}-\d{2}|\d{1,2}\s+[а-яА-ЯёЁ]+\s+\d{4})[»"']?`)
	reTORG12NumDate = regexp.MustCompile(`(?i)(?:товарная\s+накладная|номер\s+документа)\D{0,25}?([A-Za-zА-Яа-я0-9][A-Za-zА-Яа-я0-9\-/]{0,24})\s+(\d{2}\.\d{2}\.\d{4}|\d{4}-\d{2}-\d{2}|\d{1,2}\s+[а-яА-ЯёЁ]+\s+\d{4})`)
	reNumOnly       = regexp.MustCompile(`(?i)(?:№|номер\s+документа[:\s]*)\s*([A-Za-zА-Яа-я0-9][A-Za-zА-Яа-я0-9\-/]{0,24})`)
	reDateNum       = regexp.MustCompile(`\b(\d{2}\.\d{2}\.\d{4}|\d{4}-\d{2}-\d{2}|\d{2}/\d{2}/\d{4})\b`)
	reDateRuText    = regexp.MustCompile(`(?i)[«"']?(\d{1,2})[»"']?\s+(январ[яь]|феврал[яь]|март[а]?|апрел[яь]|ма[яй]|июн[яь]|июл[яь]|август[а]?|сентябр[яь]|октябр[яь]|ноябр[яь]|декабр[яь])\s+(\d{4})`)
)

func extractAlgoNumberAndDate(lines []string, tables [][][]string) (number, date string) {
	// Сначала ищем «№ X от DATE» или «ТОВАРНАЯ НАКЛАДНАЯ X DATE» в заголовке.
	limit := len(lines)
	if limit > 40 {
		limit = 40
	}
	for i, line := range lines[:limit] {
		low := strings.ToLower(line)
		// Пропускаем строки про договор, доверенность, ТТН или форму Постановления Правительства.
		if strings.Contains(low, "договор") || strings.Contains(low, "постановлен") || strings.Contains(low, "окуд") ||
			strings.Contains(low, "доверенност") || strings.Contains(low, "транспортн") {
			continue
		}
		if m := reDocNumDate.FindStringSubmatch(line); len(m) == 3 {
			num := strings.TrimSpace(strings.TrimRight(m[1], ".,;"))
			dt := parseAlgoDate(m[2])
			if num != "" && dt != "" {
				return num, dt
			}
		}
		if m := reTORG12NumDate.FindStringSubmatch(line); len(m) == 3 {
			num := strings.TrimSpace(strings.TrimRight(m[1], ".,;"))
			dt := parseAlgoDate(m[2])
			if num != "" && dt != "" && !isFormCodeNumber(num) {
				return num, dt
			}
		}
		if strings.Contains(low, "номер документа") && strings.Contains(low, "дата") && i+1 < len(lines) {
			if m := reTORG12NumDate.FindStringSubmatch("номер документа " + lines[i+1]); len(m) == 3 {
				num := strings.TrimSpace(strings.TrimRight(m[1], ".,;"))
				dt := parseAlgoDate(m[2])
				if num != "" && dt != "" && !isFormCodeNumber(num) {
					return num, dt
				}
			}
		}
	}

	// Табличный заголовок (например ТОРГ-12: «Номер документа | Дата составления» в одной строке, значения ниже).
	for _, tbl := range tables {
		for r := 0; r < len(tbl)-1; r++ {
			numCol, dateCol := -1, -1
			for c, cell := range tbl[r] {
				low := strings.ToLower(cell)
				if strings.Contains(low, "номер документа") {
					numCol = c
				}
				if strings.Contains(low, "дата составления") || low == "дата" {
					dateCol = c
				}
			}
			if numCol >= 0 || dateCol >= 0 {
				next := tbl[r+1]
				if numCol >= 0 && numCol < len(next) && number == "" {
					number = strings.TrimSpace(next[numCol])
				}
				if dateCol >= 0 && dateCol < len(next) && date == "" {
					date = parseAlgoDate(next[dateCol])
				}
				if number != "" && date != "" {
					return number, date
				}
			}
		}
	}

	// Фолбэк: отдельный номер и отдельная дата в первых строках шапки.
	for _, line := range lines[:limit] {
		low := strings.ToLower(line)
		if strings.Contains(low, "договор") || strings.Contains(low, "постановлен") || strings.Contains(low, "унифицирован") ||
			strings.Contains(low, "сч.") || (strings.Contains(low, "счет") && strings.Contains(low, "407")) ||
			strings.Contains(low, "склад") || strings.Contains(low, "основан") || strings.Contains(low, "транспортн") ||
			strings.Contains(low, "доверенност") || strings.Contains(low, "р/с") || strings.Contains(low, "к/с") ||
			strings.Contains(low, "инн") || strings.Contains(low, "окпо") || strings.Contains(low, "окуд") {
			continue
		}
		if number == "" {
			if m := reNumOnly.FindStringSubmatch(line); len(m) == 2 {
				cand := strings.TrimSpace(m[1])
				if len(cand) <= 18 && !isLongAccountNumber(cand) && !isFormCodeNumber(cand) {
					number = cand
				}
			}
		}
		if date == "" {
			date = parseAlgoDate(line)
		}
	}
	return number, date
}

func isFormCodeNumber(s string) bool {
	up := strings.ToUpper(strings.TrimSpace(s))
	switch up {
	case "ТОРГ-12", "ТОРГ12", "УПД", "КС-2", "КС-3", "М-15", "Т-1", "1-Т":
		return true
	}
	return false
}

func isLongAccountNumber(s string) bool {
	return len(digitsOnly(s)) >= 15
}

func parseAlgoDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if m := reDateNum.FindStringSubmatch(s); len(m) == 2 {
		return normalizeDate(m[1])
	}
	if m := reDateRuText.FindStringSubmatch(s); len(m) == 4 {
		day, _ := strconv.Atoi(m[1])
		year, _ := strconv.Atoi(m[3])
		mon := ruMonthNumber(m[2])
		if day >= 1 && day <= 31 && mon >= 1 && mon <= 12 && year >= 1990 && year <= 2100 {
			return fmt.Sprintf("%04d-%02d-%02d", year, mon, day)
		}
	}
	return ""
}

func ruMonthNumber(m string) int {
	low := strings.ToLower(m)
	switch {
	case strings.HasPrefix(low, "янв"):
		return 1
	case strings.HasPrefix(low, "фев"):
		return 2
	case strings.HasPrefix(low, "мар"):
		return 3
	case strings.HasPrefix(low, "апр"):
		return 4
	case strings.HasPrefix(low, "ма"):
		return 5
	case strings.HasPrefix(low, "июн"):
		return 6
	case strings.HasPrefix(low, "июл"):
		return 7
	case strings.HasPrefix(low, "авг"):
		return 8
	case strings.HasPrefix(low, "сен"):
		return 9
	case strings.HasPrefix(low, "окт"):
		return 10
	case strings.HasPrefix(low, "ноя"):
		return 11
	case strings.HasPrefix(low, "дек"):
		return 12
	default:
		return 0
	}
}

var reContract = regexp.MustCompile(`(?i)(?:основание|договор)\s*[:\-]?\s*(.+)`)

func extractAlgoContract(lines []string) string {
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		low := strings.ToLower(trimmed)
		if strings.HasPrefix(trimmed, "(") && strings.HasSuffix(trimmed, ")") {
			continue
		}
		if strings.Contains(low, "(соглашение)") || strings.Contains(low, "при наличии") ||
			strings.Contains(low, "вид операции") || strings.Contains(low, "прослеживаем") ||
			strings.Contains(low, "декларац") || strings.Contains(low, "партии товара") ||
			strings.Contains(low, "договора товара") || strings.Contains(low, "заказ-наряд") ||
			strings.Contains(low, "заказ-нард") {
			continue
		}
		if strings.Contains(low, "договор") || strings.Contains(low, "основание:") {
			if m := reContract.FindStringSubmatch(line); len(m) == 2 {
				val := strings.TrimSpace(m[1])
				if runes := []rune(val); len(runes) > 120 {
					val = string(runes[:120])
				}
				if val != "" && !strings.EqualFold(val, "без договора") {
					if strings.HasPrefix(strings.ToLower(line), "договор") && !strings.HasPrefix(strings.ToLower(val), "договор") {
						return "Договор " + val
					}
					return val
				}
			}
		}
	}
	return ""
}

// ── 3. Контрагенты (Продавец / Покупатель) ─────────────────────────────────

var (
	reINNKPP = regexp.MustCompile(`(?i)инн(?:\s*/\s*кпп)?[^0-9]{0,12}(\d{10,12})\s*[/\\]\s*(\d{9})`)
	reINN    = regexp.MustCompile(`(?i)инн[^0-9]{0,10}(\d{10,19})`)
	reKPP    = regexp.MustCompile(`(?i)кпп[^0-9]{0,10}(\d{9})`)
	reBIK    = regexp.MustCompile(`(?i)бик[^0-9]{0,10}(\d{9})`)
	reAcc    = regexp.MustCompile(`(?i)(?:р/с|р\.с\.|расч[её]тн\S*\s+сч\S*|сч\.?\s*№)[^0-9]{0,10}(\d{20})`)
	reOGRN   = regexp.MustCompile(`(?i)огрн\S*[^0-9]{0,10}(\d{13,15})`)
	reOrg    = regexp.MustCompile(`(?i)((?:ООО|ЗАО|ОАО|ПАО|АО|ИП|ФГУП|МУП|ГБУ|НКО|Общество с ограниченной ответственностью|Индивидуальный предприниматель)\s+[^,\t|;\n]{2,80})`)
)

func extractAlgoCounterparties(lines []string, tables [][][]string) (seller, buyer Counterparty) {
	sellerLabels := []string{"поставщик", "продавец", "исполнитель", "получатель", "популятель"}
	buyerLabels := []string{"покупатель", "заказчик", "плательщик", "платеншик", "плательшик"}

	fillFromSegment := func(cp *Counterparty, seg string) {
		if m := reINNKPP.FindStringSubmatch(seg); len(m) == 3 {
			if cp.INN == "" {
				cp.INN = m[1]
			}
			if cp.KPP == "" {
				cp.KPP = m[2]
			}
		}
		if cp.INN == "" {
			if m := reINN.FindStringSubmatch(seg); len(m) == 2 {
				rawDigits := m[1]
				if len(rawDigits) == 19 {
					// Частый случай склейки ИНН (10) + КПП (9) в OCR.
					cp.INN = rawDigits[:10]
					if cp.KPP == "" {
						cp.KPP = rawDigits[10:]
					}
				} else if len(rawDigits) == 10 || len(rawDigits) == 12 {
					cp.INN = rawDigits
				}
			}
		}
		if cp.KPP == "" {
			if m := reKPP.FindStringSubmatch(seg); len(m) == 2 {
				cp.KPP = m[1]
			}
		}
		if cp.BIK == "" {
			if m := reBIK.FindStringSubmatch(seg); len(m) == 2 {
				cp.BIK = m[1]
			}
		}
		if cp.Account == "" {
			if m := reAcc.FindStringSubmatch(seg); len(m) == 2 {
				cp.Account = m[1]
			}
		}
		if cp.OGRN == "" {
			if m := reOGRN.FindStringSubmatch(seg); len(m) == 2 {
				cp.OGRN = m[1]
			}
		}
		if cp.Name == "" {
			cp.Name = pickNonBankOrgName(seg)
		}
	}

	// Сначала ищем по строкам текста (с захватом следующей/предыдущей строки, если реквизиты вынесены на соседние строки).
	for i, line := range lines {
		low := strings.ToLower(line)
		isConsignee := strings.Contains(low, "грузополучател") || strings.Contains(low, "грузопополучател")
		isShipper := strings.Contains(low, "грузоотправител")
		isBankHeader := strings.Contains(low, "банк получател") || strings.Contains(low, "банк отправител") || strings.Contains(low, "банк плательщик")
		isSeller := (hasAnyLabel(low, sellerLabels) || isShipper) && !isBankHeader && !isConsignee
		isBuyer := (hasAnyLabel(low, buyerLabels) || isConsignee) && !isBankHeader
		if !isSeller && !isBuyer {
			continue
		}
		seg := line
		if i+1 < len(lines) {
			nextLow := strings.ToLower(lines[i+1])
			nextBelongsToFollowingRole := false
			if i+2 < len(lines) {
				next2Low := strings.ToLower(lines[i+2])
				if hasAnyLabel(next2Low, sellerLabels) || hasAnyLabel(next2Low, buyerLabels) ||
					strings.Contains(next2Low, "грузополучател") || strings.Contains(next2Low, "грузоотправител") {
					nextBelongsToFollowingRole = true
				}
			}
			if !nextBelongsToFollowingRole &&
				!hasAnyLabel(nextLow, sellerLabels) && !hasAnyLabel(nextLow, buyerLabels) &&
				!strings.Contains(nextLow, "грузополучател") && !strings.Contains(nextLow, "грузоотправител") &&
				!strings.Contains(nextLow, "банк получател") && !strings.Contains(nextLow, "наименование") {
				seg += " " + lines[i+1]
			}
		}
		// Если в строке есть двоеточие, пробуем вытащить имя сразу после метки.
		afterLabel := extractAfterRoleLabel(line)
		if isSeller {
			fillFromSegment(&seller, seg)
			// В платёжной шапке и в ТОРГ-12 из PDF строка с названием/ИНН/р/с может идти в 1-3 строках перед меткой.
			for back := i - 1; back >= 0 && back >= i-3; back-- {
				bLow := strings.ToLower(lines[back])
				if hasAnyLabel(bLow, buyerLabels) || strings.Contains(bLow, "грузополучател") || strings.Contains(bLow, "образец") || strings.Contains(bLow, "окуд") {
					break
				}
				fillFromSegment(&seller, lines[back])
			}
			if seller.Account == "" && i > 0 {
				joined := lines[i-1] + " " + stripRoleWord(line)
				if m := reAcc.FindStringSubmatch(joined); len(m) == 2 {
					seller.Account = m[1]
				}
			}
			if seller.Name == "" && afterLabel != "" {
				seller.Name = cleanOrgName(afterLabel)
			}
		} else if isBuyer {
			fillFromSegment(&buyer, seg)
			for back := i - 1; back >= 0 && back >= i-3; back-- {
				bLow := strings.ToLower(lines[back])
				if hasAnyLabel(bLow, sellerLabels) || strings.Contains(bLow, "грузоотправител") || strings.Contains(bLow, "вид деятельности") || strings.Contains(bLow, "окдп") || strings.Contains(bLow, "структурное подразделение") {
					break
				}
				fillFromSegment(&buyer, lines[back])
			}
			if buyer.Account == "" && i > 0 {
				joined := lines[i-1] + " " + stripRoleWord(line)
				if m := reAcc.FindStringSubmatch(joined); len(m) == 2 {
					buyer.Account = m[1]
				}
			}
			if buyer.Name == "" && afterLabel != "" {
				buyer.Name = cleanOrgName(afterLabel)
			}
		}
	}

	// Также проверяем банковскую шапку (БИК / р/с продавца в счёте на оплату).
	fullHead := strings.Join(lines[:minInt(len(lines), 35)], "\n")
	if seller.BIK == "" {
		if m := reBIK.FindStringSubmatch(fullHead); len(m) == 2 {
			seller.BIK = m[1]
		}
	}
	if seller.Account == "" {
		if m := reAcc.FindStringSubmatch(fullHead); len(m) == 2 {
			seller.Account = m[1]
		}
	}

	// Фолбэк для ИНН: если продавец/покупатель остались без ИНН, берём первые два валидных ИНН из текста.
	if seller.INN == "" || buyer.INN == "" {
		inns := collectValidINNs(fullHead)
		for _, inn := range inns {
			if seller.INN == "" {
				seller.INN = inn
			} else if buyer.INN == "" && inn != seller.INN {
				buyer.INN = inn
			}
		}
	}

	// Фолбэк для имён организаций, если роли не были явно подписаны.
	if seller.Name == "" || buyer.Name == "" {
		for _, m := range reOrg.FindAllStringSubmatch(fullHead, -1) {
			name := cleanOrgName(m[1])
			if name == "" {
				continue
			}
			if seller.Name == "" {
				seller.Name = name
			} else if buyer.Name == "" && !strings.EqualFold(name, seller.Name) {
				buyer.Name = name
			}
		}
	}

	_ = tables
	return cleanCounterparty(seller), cleanCounterparty(buyer)
}

func hasAnyLabel(low string, labels []string) bool {
	for _, l := range labels {
		if strings.Contains(low, l) {
			return true
		}
	}
	return false
}

func pickNonBankOrgName(seg string) string {
	var fallback string
	for _, idx := range reOrg.FindAllStringSubmatchIndex(seg, -1) {
		if len(idx) < 4 {
			continue
		}
		start, end := idx[2], idx[3]
		name := cleanOrgName(seg[start:end])
		if name == "" {
			continue
		}
		lowName := strings.ToLower(name)
		prefix := ""
		if start > 0 {
			lo := start - 6
			if lo < 0 {
				lo = 0
			}
			prefix = strings.ToLower(seg[lo:start])
		}
		isServicingBank := strings.Contains(lowName, "банк") &&
			(strings.HasSuffix(strings.TrimRight(prefix, " \t"), " в") || strings.TrimSpace(prefix) == "в")
		if isServicingBank {
			continue
		}
		if !strings.Contains(lowName, "банк") {
			return name
		}
		if fallback == "" {
			fallback = name
		}
	}
	return fallback
}

func stripRoleWord(line string) string {
	for _, kw := range []string{"Грузоотправитель", "Грузополучатель", "Поставщик", "Плательщик"} {
		if strings.HasPrefix(line, kw) {
			return strings.TrimSpace(strings.TrimPrefix(line, kw))
		}
	}
	return line
}

func extractAfterRoleLabel(line string) string {
	idx := strings.IndexByte(line, ':')
	if idx < 0 || idx+1 >= len(line) {
		return ""
	}
	rest := strings.TrimSpace(line[idx+1:])
	// Отрезаем хвост начиная с «ИНН» или «, ИНН».
	if pos := strings.Index(strings.ToLower(rest), "инн"); pos > 0 {
		rest = strings.TrimSpace(rest[:pos])
	}
	if pos := strings.IndexByte(rest, '\t'); pos > 0 {
		rest = strings.TrimSpace(rest[:pos])
	}
	return strings.TrimRight(rest, ",;:- ")
}

func cleanOrgName(s string) string {
	s = strings.TrimSpace(s)
	if pos := strings.Index(strings.ToLower(s), "инн"); pos > 0 {
		s = strings.TrimSpace(s[:pos])
	}
	if pos := strings.Index(strings.ToLower(s), "кпп"); pos > 0 {
		s = strings.TrimSpace(s[:pos])
	}
	return fixCyrillicHomoglyphs(strings.TrimRight(strings.TrimSpace(s), ",;:- "))
}

// fixCyrillicHomoglyphs исправляет случайные латинские гомоглифы внутри преимущественно
// кириллических слов (частый артефакт OCR вроде «ООО "Аlьфа"» или «ЗАО "Милaна"»),
// не трогая чисто латинские слова и аббревиатуры (Samsung, HP, USB, LLC).
func fixCyrillicHomoglyphs(s string) string {
	latToCyr := map[rune]rune{
		'A': 'А', 'B': 'В', 'C': 'С', 'E': 'Е', 'H': 'Н', 'K': 'К',
		'M': 'М', 'O': 'О', 'P': 'Р', 'T': 'Т', 'X': 'Х',
		'a': 'а', 'c': 'с', 'e': 'е', 'o': 'о', 'p': 'р', 'x': 'х', 'y': 'у',
	}
	words := strings.Split(s, " ")
	for wi, w := range words {
		cyr, lat := 0, 0
		allLatHomoglyphs := true
		for _, r := range w {
			if (r >= 'А' && r <= 'я') || r == 'Ё' || r == 'ё' {
				cyr++
			} else if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
				lat++
				if _, ok := latToCyr[r]; !ok {
					allLatHomoglyphs = false
				}
			}
		}
		if cyr == 0 || lat == 0 || !allLatHomoglyphs {
			continue
		}
		var b strings.Builder
		for _, r := range w {
			if repl, ok := latToCyr[r]; ok {
				b.WriteRune(repl)
			} else {
				b.WriteRune(r)
			}
		}
		words[wi] = b.String()
	}
	return strings.Join(words, " ")
}

var reAnyINN = regexp.MustCompile(`\b(\d{10}|\d{12})\b`)

func collectValidINNs(text string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, m := range reAnyINN.FindAllStringSubmatch(text, -1) {
		cand := m[1]
		if !seen[cand] && ValidateINN(cand) == nil {
			seen[cand] = true
			out = append(out, cand)
		}
	}
	return out
}

// ── 4. Табличная часть (позиции) ───────────────────────────────────────────

type colMap struct {
	lineNo     int
	name       int
	article    int
	unit       int
	quantity   int
	price      int
	vatRate    int
	noVAT      int
	vatAmt     int
	withVAT    int
	genericSum int
}

func newColMap() colMap {
	return colMap{
		lineNo: -1, name: -1, article: -1, unit: -1,
		quantity: -1, price: -1, vatRate: -1,
		noVAT: -1, vatAmt: -1, withVAT: -1, genericSum: -1,
	}
}

func (c colMap) score() int {
	n := 0
	if c.name >= 0 {
		n += 2
	}
	if c.quantity >= 0 {
		n++
	}
	if c.price >= 0 {
		n++
	}
	if c.noVAT >= 0 || c.withVAT >= 0 || c.genericSum >= 0 {
		n++
	}
	return n
}

func extractAlgoItems(tables [][][]string, plainLines []string) ([]LineItem, Totals) {
	var allItems []LineItem
	var totals Totals
	hasGrandTotal := false

	activeMap := newColMap()
	hasActiveMap := false

	for _, tbl := range tables {
		items, tblTotals, tblIsGrand, usedMap, ownHeader := parseItemsFromTableWithInherited(tbl, activeMap, hasActiveMap, len(allItems))
		if ownHeader {
			activeMap = usedMap
			hasActiveMap = true
		}
		if len(items) > 0 {
			allItems = append(allItems, items...)
		}
		if !tblTotals.TotalWithVAT.IsZero() || !tblTotals.AmountWithoutVAT.IsZero() || !tblTotals.VATAmount.IsZero() {
			if tblIsGrand || !hasGrandTotal {
				if tblIsGrand {
					hasGrandTotal = true
				}
				if !tblTotals.AmountWithoutVAT.IsZero() {
					totals.AmountWithoutVAT = tblTotals.AmountWithoutVAT
				}
				if !tblTotals.VATAmount.IsZero() {
					totals.VATAmount = tblTotals.VATAmount
				}
				if !tblTotals.TotalWithVAT.IsZero() {
					totals.TotalWithVAT = tblTotals.TotalWithVAT
				}
			}
		}
	}

	if len(allItems) > 0 {
		return allItems, totals
	}

	// Фолбэк для плоского текста без HTML/Markdown/TSV разделителей.
	return parseItemsFromPlainLines(plainLines), Totals{}
}

func parseItemsFromTable(tbl [][]string) ([]LineItem, Totals) {
	items, totals, _, _, _ := parseItemsFromTableWithInherited(tbl, newColMap(), false, 0)
	return items, totals
}

func looksLikeContinuationTable(tbl [][]string, cm colMap) bool {
	if cm.name < 0 || cm.score() < 3 || len(tbl) == 0 {
		return false
	}
	goodRows := 0
	for _, row := range tbl {
		if isColumnNumberRow(row) {
			continue
		}
		joinedLow := strings.ToLower(strings.Join(row, " "))
		if isSummaryRowText(joinedLow) {
			continue
		}
		name := cellAt(row, cm.name)
		if len([]rune(name)) < 2 {
			continue
		}
		numMatches := 0
		if !cellDecimal(row, cm.quantity).IsZero() {
			numMatches++
		}
		if !cellDecimal(row, cm.price).IsZero() {
			numMatches++
		}
		if !cellDecimal(row, cm.noVAT).IsZero() {
			numMatches++
		}
		if !cellDecimal(row, cm.withVAT).IsZero() {
			numMatches++
		}
		if !cellDecimal(row, cm.genericSum).IsZero() {
			numMatches++
		}
		if numMatches >= 2 || (numMatches >= 1 && digitsOnly(cellAt(row, cm.lineNo)) != "") {
			goodRows++
		}
	}
	return goodRows > 0
}

func parseItemsFromTableWithInherited(tbl [][]string, inherited colMap, hasInherited bool, baseLineNo int) (items []LineItem, totals Totals, isGrandTotal bool, usedMap colMap, ownHeader bool) {
	if len(tbl) == 0 {
		return nil, Totals{}, false, newColMap(), false
	}

	headerRowIdx := -1
	bestMap := newColMap()

	// Сканируем всю таблицу: glm-ocr часто помещает весь бланк УПД/ТОРГ-12
	// в одну общую HTML-таблицу, где шапка товарной части начинается с 10–25 строки.
	if len(tbl) >= 2 {
		maxScan := len(tbl) - 1
		for r := 0; r < maxScan; r++ {
			cm := mapHeaderRow(tbl[r])
			// Проверяем двух- и трёхстрочную шапку (r + r+1 [+ r+2]), характерную для УПД и ТОРГ-12.
			if r+1 < len(tbl) && !looksLikeDataRow(tbl[r+1]) {
				merged2 := mergeHeaderRows(tbl[r], tbl[r+1])
				cm2 := mapHeaderRow(merged2)
				if cm2.score() >= cm.score() && cm2.score() > 0 {
					cm = cm2
					endIdx := r + 1
					if r+2 < len(tbl) && !looksLikeDataRow(tbl[r+2]) && !isColumnNumberRow(tbl[r+2]) {
						merged3 := mergeHeaderRows(merged2, tbl[r+2])
						cm3 := mapHeaderRow(merged3)
						if cm3.score() >= cm.score() && cm3.score() > 0 {
							cm = cm3
							endIdx = r + 2
						}
					}
					if cm.score() > bestMap.score() {
						bestMap = cm
						headerRowIdx = endIdx
					}
					continue
				}
			}
			if cm.score() > bestMap.score() {
				bestMap = cm
				headerRowIdx = r
			}
		}
	}

	startRow := headerRowIdx + 1
	if headerRowIdx >= 0 && bestMap.score() >= 3 && bestMap.name >= 0 {
		ownHeader = true
		usedMap = bestMap
	} else if hasInherited && looksLikeContinuationTable(tbl, inherited) {
		bestMap = inherited
		usedMap = inherited
		startRow = 0
	} else {
		return nil, Totals{}, false, newColMap(), false
	}

	for r := startRow; r < len(tbl); r++ {
		row := tbl[r]
		if isColumnNumberRow(row) {
			continue
		}
		joinedLow := strings.ToLower(strings.Join(row, " "))
		if isSummaryRowText(joinedLow) {
			rowGrand := !strings.Contains(joinedLow, "по странице") && !strings.Contains(joinedLow, "на странице")
			if rowGrand {
				isGrandTotal = true
			}
			if rowGrand || !isGrandTotal {
				extractTotalsFromRow(row, bestMap, &totals, rowGrand)
			}
			continue
		}

		name := cellAt(row, bestMap.name)
		if name == "" || len(name) < 2 {
			continue
		}

		qty := cellDecimal(row, bestMap.quantity)
		price := cellDecimal(row, bestMap.price)
		vatRate := normalizeVATRate(cellAt(row, bestMap.vatRate))
		noVAT := cellDecimal(row, bestMap.noVAT)
		vatAmt := cellDecimal(row, bestMap.vatAmt)
		withVAT := cellDecimal(row, bestMap.withVAT)
		genSum := cellDecimal(row, bestMap.genericSum)

		// Если в таблице нет чисел вообще — это декоративная или текстовая строка.
		if qty.IsZero() && price.IsZero() && noVAT.IsZero() && withVAT.IsZero() && genSum.IsZero() {
			continue
		}

		// Если glm-ocr потерял последний заголовок <th> (например «Сумма с учетом НДС»),
		// а в строках данных за суммой НДС идёт лишняя числовая колонка — подхватываем её.
		if bestMap.withVAT < 0 && bestMap.noVAT >= 0 && bestMap.vatAmt >= 0 && len(row) > bestMap.vatAmt+1 {
			if extra := cellDecimal(row, bestMap.vatAmt+1); extra.IsPositive() {
				withVAT = extra
			}
		}
		// Если в 15-колоночной таблице (ТОРГ-12 от glm-ocr) за «Без НДС» идут [ставка%, НДС, с НДС],
		// но из-за colspan в шапке колонки НДС/С НДС не сопоставились по заголовку — восстанавливаем по арифметике.
		if bestMap.noVAT >= 0 && noVAT.IsPositive() && len(row) > bestMap.noVAT+3 {
			rawRateCell := cellAt(row, bestMap.noVAT+1)
			lowRateCell := strings.ToLower(rawRateCell)
			if strings.Contains(rawRateCell, "%") || strings.Contains(lowRateCell, "без") {
				candVAT := cellDecimal(row, bestMap.noVAT+2)
				candWithVAT := cellDecimal(row, bestMap.noVAT+3)
				if candWithVAT.IsPositive() &&
					noVAT.Add(candVAT).Sub(candWithVAT).Abs().LessThanOrEqual(decimal.NewFromFloat(0.05)) {
					if vatRate == "" {
						vatRate = normalizeVATRate(rawRateCell)
					}
					if vatAmt.IsZero() {
						vatAmt = candVAT
					}
					if withVAT.IsZero() || withVAT.Equal(decimal.Zero) {
						withVAT = candWithVAT
					}
				}
			}
		}

		// Разруливаем общую колонку «Сумма», когда нет раздельных «Без НДС» и «С НДС».
		if !genSum.IsZero() && noVAT.IsZero() && withVAT.IsZero() {
			if vatAmt.IsZero() && (vatRate == "" || vatRate == "0%" || vatRate == "Без НДС") {
				noVAT = genSum
				withVAT = genSum
			} else if !vatAmt.IsZero() {
				if rate, isNoVAT, hasRate := parseVATRate(vatRate); hasRate && !isNoVAT && rate.GreaterThan(decimal.Zero) {
					// Проверяем, включает ли genSum НДС или нет.
					calcOnGen := genSum.Mul(rate).Div(decimal.NewFromInt(100)).Round(2)
					if calcOnGen.Sub(vatAmt).Abs().LessThanOrEqual(decimal.NewFromFloat(1.0)) {
						noVAT = genSum
						withVAT = genSum.Add(vatAmt)
					} else {
						withVAT = genSum
						noVAT = genSum.Sub(vatAmt)
					}
				} else {
					withVAT = genSum
					noVAT = genSum.Sub(vatAmt)
				}
			} else {
				withVAT = genSum
				if rate, isNoVAT, hasRate := parseVATRate(vatRate); hasRate && !isNoVAT && rate.GreaterThan(decimal.Zero) {
					denom := decimal.NewFromInt(100).Add(rate)
					vatAmt = withVAT.Mul(rate).Div(denom).Round(2)
					noVAT = withVAT.Sub(vatAmt)
				} else {
					noVAT = genSum
				}
			}
		}

		// Дозаполняем очевидные производные суммы, если одна из 3 колонок отсутствует.
		if withVAT.IsZero() && !noVAT.IsZero() {
			withVAT = noVAT.Add(vatAmt)
		} else if noVAT.IsZero() && !withVAT.IsZero() {
			noVAT = withVAT.Sub(vatAmt)
		}

		lineNo := baseLineNo + len(items) + 1
		if rawNo := digitsOnly(cellAt(row, bestMap.lineNo)); rawNo != "" {
			if n, err := strconv.Atoi(rawNo); err == nil && n > 0 && n < 10000 {
				lineNo = n
			}
		}

		items = append(items, LineItem{
			LineNo:           lineNo,
			Name:             name,
			Article:          cellAt(row, bestMap.article),
			Unit:             cellAt(row, bestMap.unit),
			Quantity:         qty,
			Price:            price,
			VATRate:          vatRate,
			AmountWithoutVAT: noVAT,
			VATAmount:        vatAmt,
			AmountWithVAT:    withVAT,
			Confidence:       0.90,
		})
	}

	return items, totals, isGrandTotal, usedMap, ownHeader
}

func mergeHeaderRows(r1, r2 []string) []string {
	n := len(r1)
	if len(r2) > n {
		n = len(r2)
	}
	out := make([]string, n)
	for i := 0; i < n; i++ {
		var parts []string
		if i < len(r1) && strings.TrimSpace(r1[i]) != "" {
			parts = append(parts, strings.TrimSpace(r1[i]))
		}
		if i < len(r2) && strings.TrimSpace(r2[i]) != "" {
			parts = append(parts, strings.TrimSpace(r2[i]))
		}
		out[i] = strings.Join(parts, " ")
	}
	return out
}

func mapHeaderRow(row []string) colMap {
	cm := newColMap()
	for i, raw := range row {
		low := strings.ToLower(strings.TrimSpace(raw))
		if low == "" {
			continue
		}
		switch {
		case cm.lineNo < 0 && (low == "№" || low == "n" || strings.Contains(low, "п/п") || low == "№ п/п" || strings.Contains(low, "номер по пор") || strings.Contains(low, "no-мер")):
			cm.lineNo = i
		case cm.name < 0 && (strings.Contains(low, "наименование") || strings.Contains(low, "товары") || strings.Contains(low, "работы, услуги") || low == "товар" || low == "услуга"):
			cm.name = i
		case cm.article < 0 && (strings.Contains(low, "артикул") || low == "код" || strings.Contains(low, "код товара")):
			cm.article = i
		case cm.unit < 0 && (strings.Contains(low, "ед.") || strings.Contains(low, "единиц") || low == "ед" || low == "еи" || strings.Contains(low, "изм")):
			cm.unit = i
		case cm.quantity < 0 && (strings.Contains(low, "кол-во") || strings.Contains(low, "колич") || low == "кол." || low == "к-во") &&
			!strings.Contains(low, "одном месте") && !strings.Contains(low, "одной месте") && !strings.Contains(low, "мест, штук") && !strings.Contains(low, "упаковк"):
			cm.quantity = i
		case cm.price < 0 && (strings.Contains(low, "цена") || strings.Contains(low, "тариф")):
			cm.price = i
		case cm.noVAT < 0 && (strings.Contains(low, "без ндс") || strings.Contains(low, "без учета ндс") || strings.Contains(low, "без учёта ндс") || strings.Contains(low, "без налога")):
			cm.noVAT = i
		case cm.withVAT < 0 && (strings.Contains(low, "с ндс") || strings.Contains(low, "с учетом ндс") || strings.Contains(low, "с учётом ндс") || strings.Contains(low, "с налогом") || strings.Contains(low, "всего с")):
			cm.withVAT = i
		case cm.vatRate < 0 && (strings.Contains(low, "ставка") || low == "ндс %" || low == "% ндс" || low == "ндс"):
			cm.vatRate = i
		case cm.vatAmt < 0 && (strings.Contains(low, "сумма ндс") || strings.Contains(low, "сумма налога") || (strings.Contains(low, "ндс, руб") && !strings.Contains(low, "без"))):
			cm.vatAmt = i
		case cm.genericSum < 0 && (strings.Contains(low, "сумма") || strings.Contains(low, "стоимость") || low == "всего"):
			cm.genericSum = i
		}
	}
	// В ТОРГ-12 у glm-ocr колонка «сумма, руб. коп.» сразу после «НДС ставка,%» — это сумма НДС.
	if cm.vatRate >= 0 && cm.vatAmt < 0 && cm.genericSum == cm.vatRate+1 {
		cm.vatAmt = cm.genericSum
		cm.genericSum = -1
	}
	return cm
}

func looksLikeDataRow(row []string) bool {
	if len(row) < 3 {
		return false
	}
	numCells := 0
	for _, c := range row {
		if _, err := parseDecimalString(c); err == nil && digitsOnly(c) != "" {
			numCells++
		}
	}
	return numCells >= 3
}

// isColumnNumberRow пропускает строку нумерации граф «1 | 2 | 3 | 4 | 5...» в УПД/ТОРГ-12.
func isColumnNumberRow(row []string) bool {
	nonEmpty := 0
	seqNums := 0
	for _, c := range row {
		t := strings.TrimSpace(c)
		if t == "" {
			continue
		}
		nonEmpty++
		if n, err := strconv.Atoi(strings.TrimRight(t, "абab")); err == nil && n >= 1 && n <= 25 {
			seqNums++
		}
	}
	return nonEmpty >= 3 && seqNums*10 >= nonEmpty*8
}

func isSummaryRowText(low string) bool {
	for _, kw := range []string{"итого", "всего к оплате", "всего по странице", "всего с ндс", "всего без ндс", "в том числе ндс", "в т.ч. ндс", "без налога (ндс)", "итого без ндс"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func extractTotalsFromRow(row []string, cm colMap, totals *Totals, overwrite bool) {
	low := strings.ToLower(strings.Join(row, " "))
	if v := cellDecimal(row, cm.noVAT); !v.IsZero() && (overwrite || totals.AmountWithoutVAT.IsZero()) {
		totals.AmountWithoutVAT = v
	}
	if v := cellDecimal(row, cm.vatAmt); !v.IsZero() && (overwrite || totals.VATAmount.IsZero()) {
		totals.VATAmount = v
	}
	if v := cellDecimal(row, cm.withVAT); !v.IsZero() && (overwrite || totals.TotalWithVAT.IsZero()) {
		totals.TotalWithVAT = v
	}
	// Если итог написан в отдельной строке «В том числе НДС: 200.00» или «Всего к оплате: 1200.00».
	lastNum := lastDecimalInRow(row)
	if lastNum.IsZero() {
		return
	}
	switch {
	case strings.Contains(low, "в том числе ндс") || strings.Contains(low, "в т.ч. ндс") || strings.Contains(low, "сумма ндс"):
		if overwrite || totals.VATAmount.IsZero() {
			totals.VATAmount = lastNum
		}
	case strings.Contains(low, "без ндс"):
		if overwrite || totals.AmountWithoutVAT.IsZero() {
			totals.AmountWithoutVAT = lastNum
		}
	case strings.Contains(low, "всего к оплате") || strings.Contains(low, "к оплате") || strings.Contains(low, "с ндс") || strings.Contains(low, "итого"):
		if overwrite || totals.TotalWithVAT.IsZero() {
			totals.TotalWithVAT = lastNum
		}
	}
}

func lastDecimalInRow(row []string) decimal.Decimal {
	for i := len(row) - 1; i >= 0; i-- {
		if d, err := parseDecimalString(row[i]); err == nil && !d.IsZero() {
			return d
		}
	}
	return decimal.Zero
}

var (
	rePlainItemQtyUnit = regexp.MustCompile(`^\s*(\d{1,4})[\.\)\s]+(.+?)\s+(\d+(?:[.,]\d+)?)\s+(шт\.?|усл\.?|кг|г|л|м|уп\.?|компл\.?|час|ед\.?|упак\.?)\s+(\d[\d\s'’]*[.,]\d{2})\s+(\d[\d\s'’]*[.,]\d{2})\s*$`)
	rePlainItemUnitQty = regexp.MustCompile(`^\s*(\d{1,4})[\.\)\s]+(.+?)\s+(шт\.?|усл\.?|кг|г|л|м|уп\.?|компл\.?|час|ед\.?|упак\.?)\s+(\d+(?:[.,]\d+)?)\s+(\d[\d\s'’]*[.,]\d{2})\s+(\d[\d\s'’]*[.,]\d{2})\s*$`)
	reTORG12Amounts    = regexp.MustCompile(`(?i)\s+(\d[\d\s'’]*[.,]\d{2})\s+(\d{1,2}(?:/\d{2,3})?%|без\s+(?:налога\s*\(?\s*)?ндс\)?)\s+(\d[\d\s'’]*[.,]\d{2}|[-—–]|0(?:[.,]0+)?)\s+(\d[\d\s'’]*[.,]\d{2})(?:\s|$)`)
	reTORG12UnitCode   = regexp.MustCompile(`(?i)(?:\s+([A-Za-zА-Яа-я0-9\-/]{1,16}))?\s+(шт\.?|пачка|уп\.?|упак\.?|коробка|компл\.?|кг|г|л|м|т|набор|рулон|лист)\s+(\d{3})\b`)
	reLineStartNum     = regexp.MustCompile(`^\s*(\d{1,4})(?:\s+(.*))?$`)
)

func parseItemsFromPlainLines(lines []string) []LineItem {
	if items := parseTORG12PlainLines(lines); len(items) > 0 {
		return items
	}
	var items []LineItem
	for _, line := range lines {
		var noStr, nameStr, unitStr, qtyStr, priceStr, sumStr string
		if m := rePlainItemQtyUnit.FindStringSubmatch(line); len(m) == 7 {
			noStr, nameStr, qtyStr, unitStr, priceStr, sumStr = m[1], m[2], m[3], m[4], m[5], m[6]
		} else if m := rePlainItemUnitQty.FindStringSubmatch(line); len(m) == 7 {
			noStr, nameStr, unitStr, qtyStr, priceStr, sumStr = m[1], m[2], m[3], m[4], m[5], m[6]
		} else {
			continue
		}
		no, _ := strconv.Atoi(noStr)
		qty, _ := parseDecimalString(qtyStr)
		price, _ := parseDecimalString(priceStr)
		sum, _ := parseDecimalString(sumStr)
		items = append(items, LineItem{
			LineNo:        no,
			Name:          strings.TrimSpace(nameStr),
			Unit:          strings.TrimRight(strings.TrimSpace(unitStr), "."),
			Quantity:      qty,
			Price:         price,
			AmountWithVAT: sum,
			Confidence:    0.75,
		})
	}
	return items
}

func parseTORG12PlainLines(lines []string) []LineItem {
	inTable := false
	skipRepeatedHeader := false
	lastLineNum := 0
	var joined []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			joined = append(joined, strings.TrimSpace(cur.String()))
			cur.Reset()
		}
	}

	for _, raw := range lines {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		low := strings.ToLower(t)
		if !inTable {
			if strings.Contains(low, "1 2 3 4 5") || strings.Contains(low, "код по оке") ||
				strings.Contains(low, "сумма без учета ндс") || strings.Contains(low, "цена, руб") ||
				strings.Contains(low, "стоимость товаров") || strings.Contains(low, "1а 2 2а") {
				inTable = true
			}
			continue
		}
		if strings.Contains(low, "1 2 3 4 5") || strings.HasPrefix(low, "1 2 3") || strings.HasPrefix(low, "1а 2 ") {
			flush()
			skipRepeatedHeader = false
			continue
		}
		if strings.Contains(low, "по странице") && (strings.HasPrefix(low, "итого") || strings.HasPrefix(low, "всего")) {
			flush()
			skipRepeatedHeader = true
			continue
		}
		if strings.HasPrefix(low, "итого") || strings.HasPrefix(low, "всего по накладной") || strings.Contains(low, "товарная накладная имеет приложение") {
			flush()
			break
		}
		if strings.Contains(low, "код по оке") || (strings.Contains(low, "наименование") && strings.Contains(low, "цена")) {
			flush()
			skipRepeatedHeader = true
			continue
		}
		if m := reLineStartNum.FindStringSubmatch(t); len(m) == 3 {
			// Новая позиция начинается с порядкового номера (исключая продолжение вроде «100 г» и годы вроде «2026» не по порядку).
			if n, err := strconv.Atoi(m[1]); err == nil && n >= 1 && n <= 9999 {
				rest := strings.TrimSpace(m[2])
				isYearLike := n >= 1900 && n <= 2100 && lastLineNum > 0 && n != lastLineNum+1
				if !isYearLike && (rest == "" || !strings.HasPrefix(rest, "%")) {
					flush()
					skipRepeatedHeader = false
					lastLineNum = n
					cur.WriteString(t)
					continue
				}
			}
		}
		if skipRepeatedHeader {
			continue
		}
		if cur.Len() > 0 {
			cur.WriteByte(' ')
			cur.WriteString(t)
		}
	}
	flush()

	var items []LineItem
	for _, row := range joined {
		m := reTORG12Amounts.FindStringSubmatchIndex(row)
		if len(m) < 10 {
			continue
		}
		noVAT, _ := parseDecimalString(row[m[2]:m[3]])
		vatRate := normalizeVATRate(row[m[4]:m[5]])
		vatAmt, _ := parseDecimalString(row[m[6]:m[7]])
		withVAT, _ := parseDecimalString(row[m[8]:m[9]])

		beforeAmounts := strings.TrimSpace(row[:m[0]])
		prefix, qty, price, ok := splitTORG12QtyPrice(beforeAmounts, noVAT, withVAT)
		if !ok {
			continue
		}

		nm := reLineStartNum.FindStringSubmatch(prefix)
		if len(nm) != 3 {
			continue
		}
		lineNo, _ := strconv.Atoi(nm[1])
		body := strings.TrimSpace(nm[2])

		var name, article, unit string
		if um := reTORG12UnitCode.FindStringSubmatchIndex(body); len(um) >= 8 {
			name = strings.TrimSpace(body[:um[0]])
			if um[2] >= 0 && um[3] > um[2] {
				candArt := strings.TrimSpace(body[um[2]:um[3]])
				if candArt != "-" && candArt != "—" {
					article = candArt
				}
			}
			unit = strings.TrimRight(strings.TrimSpace(body[um[4]:um[5]]), ".")
		} else {
			name = body
		}
		if name == "" {
			continue
		}

		items = append(items, LineItem{
			LineNo:           lineNo,
			Name:             name,
			Article:          article,
			Unit:             unit,
			Quantity:         qty,
			Price:            price,
			VATRate:          vatRate,
			AmountWithoutVAT: noVAT,
			VATAmount:        vatAmt,
			AmountWithVAT:    withVAT,
			Confidence:       0.85,
		})
	}
	return items
}

// splitTORG12QtyPrice извлекает Кол-во и Цену из конца строки перед «Сумма без НДС»,
// используя арифметическую проверку Кол-во × Цена ≈ Сумма (без/с НДС), чтобы не путать
// пробельные разделители тысяч в цене с отдельным числом количества.
func splitTORG12QtyPrice(s string, noVAT, withVAT decimal.Decimal) (prefix string, qty, price decimal.Decimal, ok bool) {
	fields := strings.Fields(s)
	if len(fields) < 3 {
		return "", decimal.Zero, decimal.Zero, false
	}
	priceEnd := len(fields)
	// Цена может состоять из 1..3 пробельных групп (например "350,00" или "1 250,00").
	for priceStart := priceEnd - 1; priceStart >= 1 && priceEnd-priceStart <= 3; priceStart-- {
		priceCandStr := strings.Join(fields[priceStart:priceEnd], " ")
		if !reMoney.MatchString(priceCandStr) {
			continue
		}
		pVal, err := parseDecimalString(priceCandStr)
		if err != nil || !pVal.IsPositive() {
			continue
		}
		// Количество стоит непосредственно перед ценой (1 токен или "1 000").
		for qtyStart := priceStart - 1; qtyStart >= 1 && priceStart-qtyStart <= 2; qtyStart-- {
			qStr := strings.Join(fields[qtyStart:priceStart], " ")
			qVal, err := parseDecimalString(qStr)
			if err != nil || !qVal.IsPositive() {
				continue
			}
			prod := qVal.Mul(pVal).Round(2)
			if (noVAT.IsPositive() && prod.Sub(noVAT).Abs().LessThanOrEqual(decimal.NewFromFloat(1.0))) ||
				(withVAT.IsPositive() && prod.Sub(withVAT).Abs().LessThanOrEqual(decimal.NewFromFloat(1.0))) {
				return strings.Join(fields[:qtyStart], " "), qVal, pVal, true
			}
		}
	}
	// Фолбэк: одиночный токен цены + одиночный токен количества.
	if pVal, err := parseDecimalString(fields[priceEnd-1]); err == nil && pVal.IsPositive() {
		if qVal, err := parseDecimalString(fields[priceEnd-2]); err == nil && qVal.IsPositive() {
			return strings.Join(fields[:priceEnd-2], " "), qVal, pVal, true
		}
	}
	return "", decimal.Zero, decimal.Zero, false
}

func cellAt(row []string, idx int) string {
	if idx < 0 || idx >= len(row) {
		return ""
	}
	return strings.TrimSpace(row[idx])
}

func cellDecimal(row []string, idx int) decimal.Decimal {
	s := cellAt(row, idx)
	if s == "" {
		return decimal.Zero
	}
	d, err := parseDecimalString(s)
	if err != nil {
		return decimal.Zero
	}
	return d
}

// ── 5. Итоги документа ─────────────────────────────────────────────────────

var reMoney = regexp.MustCompile(`(\d{1,3}(?:[\s\x{00A0}'’]\d{3})*[.,]\d{2}|\d+[.,]\d{2})`)

func extractAlgoTotals(lines []string, _ [][][]string, tableTotals Totals, items []LineItem) Totals {
	t := tableTotals

	for i, line := range lines {
		low := strings.ToLower(line)
		nums := reMoney.FindAllString(line, -1)
		if len(nums) == 0 && (strings.HasPrefix(low, "итого") || strings.HasPrefix(low, "всего по накладной")) && i+1 < len(lines) {
			nextNums := reMoney.FindAllString(lines[i+1], -1)
			if len(nextNums) >= 3 {
				nums = nextNums
			}
		}
		if len(nums) == 0 {
			continue
		}
		lastVal, err := parseDecimalString(nums[len(nums)-1])
		if err != nil || lastVal.IsZero() {
			continue
		}
		if (strings.HasPrefix(low, "итого") || strings.HasPrefix(low, "всего по накладной")) && len(nums) >= 3 {
			a, errA := parseDecimalString(nums[len(nums)-3])
			b, errB := parseDecimalString(nums[len(nums)-2])
			c, errC := parseDecimalString(nums[len(nums)-1])
			if errA == nil && errB == nil && errC == nil && a.Add(b).Sub(c).Abs().LessThanOrEqual(decimal.NewFromFloat(0.02)) {
				if t.AmountWithoutVAT.IsZero() {
					t.AmountWithoutVAT = a
				}
				if t.VATAmount.IsZero() {
					t.VATAmount = b
				}
				if t.TotalWithVAT.IsZero() {
					t.TotalWithVAT = c
				}
				continue
			}
		}
		switch {
		case strings.Contains(low, "в том числе ндс") || strings.Contains(low, "в т.ч. ндс") || strings.Contains(low, "итого ндс"):
			if t.VATAmount.IsZero() {
				t.VATAmount = lastVal
			}
		case strings.Contains(low, "итого без ндс") || strings.Contains(low, "всего без ндс"):
			if t.AmountWithoutVAT.IsZero() {
				t.AmountWithoutVAT = lastVal
			}
		case strings.Contains(low, "всего к оплате") || strings.Contains(low, "итого к оплате") || strings.Contains(low, "итого с ндс") || strings.Contains(low, "всего с ндс") || strings.HasPrefix(low, "итого:") || strings.HasPrefix(low, "итого "):
			if t.TotalWithVAT.IsZero() {
				t.TotalWithVAT = lastVal
			}
		}
	}

	// Если итоги не найдены в тексте, вычисляем из распознанных строк таблицы.
	if len(items) > 0 {
		var sumNoVAT, sumVAT, sumWithVAT decimal.Decimal
		for _, it := range items {
			sumNoVAT = sumNoVAT.Add(it.AmountWithoutVAT)
			sumVAT = sumVAT.Add(it.VATAmount)
			sumWithVAT = sumWithVAT.Add(it.AmountWithVAT)
		}
		if t.TotalWithVAT.IsZero() && !sumWithVAT.IsZero() {
			t.TotalWithVAT = sumWithVAT
		}
		if t.VATAmount.IsZero() && !sumVAT.IsZero() {
			t.VATAmount = sumVAT
		}
		if t.AmountWithoutVAT.IsZero() {
			if !t.TotalWithVAT.IsZero() {
				t.AmountWithoutVAT = t.TotalWithVAT.Sub(t.VATAmount)
			} else if !sumNoVAT.IsZero() {
				t.AmountWithoutVAT = sumNoVAT
			}
		}
	} else if t.AmountWithoutVAT.IsZero() && !t.TotalWithVAT.IsZero() {
		t.AmountWithoutVAT = t.TotalWithVAT.Sub(t.VATAmount)
	}

	return t
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func truncateRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max]) + "…"
}
