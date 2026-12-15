package dococr

import (
	"fmt"
	"html"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/shopspring/decimal"
)

// ParseDocumentText выполняет детерминированный алгоритмический разбор сырого текста
// (вывода OCR-модели, текстового слоя PDF, XLSX, DOCX, CSV, TXT и др.) в структуру Document
// по профилю по умолчанию ("ru").
func ParseDocumentText(filename, rawText string) *Document {
	return ParseDocumentTextWithProfile(filename, rawText, ProfileRU)
}

// ParseDocumentTextWithProfile выполняет детерминированный разбор текста с учётом
// регионального профиля ("ru", "md", "auto").
func ParseDocumentTextWithProfile(filename, rawText, profile string) *Document {
	tables, plainLines := parseStructuredContent(rawText)
	plainText := strings.Join(plainLines, "\n")

	cfgProfile := normalizeProfileOrDefault(profile)
	partyProfile := cfgProfile
	if cfgProfile == ProfileAuto {
		partyProfile = detectAutoProfileFromText(plainText)
	}

	doc := &Document{
		Header: Header{
			DocType:  detectAlgoDocType(plainText, filename),
			Currency: detectAlgoCurrencyForProfile(plainText, cfgProfile),
		},
		Quality: QualityMeta{
			SourceFile: filename,
			PageCount:  1,
			Profile:    cfgProfile,
			Mode:       ModeAlgo,
			Model:      "algorithm",
			Confidence: 0.85,
		},
	}

	doc.Header.Number, doc.Header.Date = extractAlgoNumberAndDateForDocType(plainLines, tables, doc.Header.DocType)
	doc.Header.Contract = extractAlgoContract(plainLines)
	doc.Header.Seller, doc.Header.Buyer = extractAlgoCounterpartiesWithProfile(doc.Header.DocType, plainLines, tables, partyProfile)
	extractAlgoRequisitionHeader(&doc.Header, plainLines, tables)

	items, tableTotals := extractAlgoItems(tables, plainLines)
	totals := extractAlgoTotals(plainLines, tables, tableTotals, items)
	if len(items) == 0 && doc.Header.DocType == DocTypeRequisition {
		if sparse := extractSparseRequisitionItems(plainLines, totals.TotalWithVAT); len(sparse) > 0 {
			items = sparse
			// Если в «Итого: ...» попала цена ячейкой выше (напр. 137,97 вместо 1 379,70), синхронизируем с выверенной строкой.
			if totals.TotalWithVAT.IsZero() || items[0].AmountWithVAT.Sub(totals.TotalWithVAT).Abs().GreaterThan(decimal.NewFromFloat(0.50)) {
				totals.AmountWithoutVAT = items[0].AmountWithVAT
				totals.TotalWithVAT = items[0].AmountWithVAT
				totals.SetOrigin(FieldAmountWithoutVAT, OriginComputed)
				totals.SetOrigin(FieldTotalWithVAT, OriginComputed)
			} else {
				totals = extractAlgoTotals(plainLines, tables, tableTotals, items)
			}
		}
	}
	doc.Items = items
	ensureTotalsOrigins(&totals)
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

	type positionedTable struct {
		pos int
		tbl [][]string
	}
	var posTables []positionedTable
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
				pos := len(plainLines)
				tbl := parseHTMLTable(ch.text)
				if len(tbl) > 0 {
					posTables = append(posTables, positionedTable{pos: pos, tbl: tbl})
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
				pos := len(plainLines)
				tbl := parseHTMLTable(ch.text)
				if len(tbl) > 0 {
					posTables = append(posTables, positionedTable{pos: pos, tbl: tbl})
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
		pos := len(plainLines)
		tbl := parseHTMLTable(src)
		if len(tbl) > 0 {
			posTables = append(posTables, positionedTable{pos: pos, tbl: tbl})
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
		if len(mdCur) >= 2 && len(mdLineIdxs) > 0 {
			posTables = append(posTables, positionedTable{pos: mdLineIdxs[0], tbl: mdCur})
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
			if len(cur) >= 2 && len(curIdxs) > 0 {
				posTables = append(posTables, positionedTable{pos: curIdxs[0], tbl: cur})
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

	// Сохраняем исходный порядок таблиц по позиции в документе (1..N),
	// чтобы при смешении текстового слоя (TSV/Markdown) и OCR-ответа (HTML) не нарушался порядок страниц.
	sort.SliceStable(posTables, func(i, j int) bool {
		return posTables[i].pos < posTables[j].pos
	})
	tables = make([][][]string, len(posTables))
	for i, pt := range posTables {
		tables[i] = pt.tbl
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

var (
	reAlgoFiscalInvoice   = regexp.MustCompile(`(?i)(?:налогов(?:ая|ой)\s+накладн(?:ая|ой)|factur[aă]\s+fiscal[aă]|seria\s+[a-z0-9\-]+\s+nr\.?)`)
	reAlgoRequisition     = regexp.MustCompile(`(?i)(?:накладная\s*\(?\s*требование\s*\)?|требование[\s\-]+накладная|форма\s*м[\-\s]*11\b)`)
	reAlgoIncomingWaybill = regexp.MustCompile(`(?i)приходн(?:ая|ой)\s+накладн(?:ая|ой)`)
	reAlgoOutgoingWaybill = regexp.MustCompile(`(?i)расходн(?:ая|ой)\s+накладн(?:ая|ой)`)
	reAlgoContFactura     = regexp.MustCompile(`(?i)(?:сч[её]т\s*(?:№|n|no|#)|cont\s+de\s+plat[aă]|factur[aă]\s+de\s+plat[aă])`)
	reAlgoPaymentRO       = regexp.MustCompile(`(?i)ordin\s+de\s+plat[aă]`)
	reAlgoCashRO          = regexp.MustCompile(`(?i)bon\s+(?:fiscal|de\s+cas[aă])`)
	reAlgoActDoc          = regexp.MustCompile(`(?i)(?:^|\s)(?:акт\s*(?:№|выполненных|оказанных|приема|приёма|сдачи)|act\s+(?:de\s+(?:primire|predare|executare|verificare)|nr\.?))`)

	reCurMDL     = regexp.MustCompile(`(?i)(?:^|[^a-zа-яёîâșțăşţ])(mdl|lei|leu|лей|леев)(?:$|[^a-zа-яёîâșțăşţ])`)
	reCurRUB     = regexp.MustCompile(`(?i)(?:^|[^a-zа-яёîâșțăşţ])(rub|rur|руб(?:л[яейь]+)?)(?:$|[^a-zа-яёîâșțăşţ])|₽`)
	reCurPMRHint = regexp.MustCompile(`(?i)(?:\bпмр\b|приднестров|тираспол|агропромбанк|ф[./]к\.?\s*\d{8,10})`)
	reCurEUR     = regexp.MustCompile(`(?i)(?:^|[^a-zа-яёîâșțăşţ])(eur|евро|euro)(?:$|[^a-zа-яёîâșțăşţ])|€`)
	reCurUSD     = regexp.MustCompile(`(?i)(?:^|[^a-zа-яёîâșțăşţ])(usd|долл(?:ар[аов]*)?)(?:$|[^a-zа-яёîâșțăşţ])|\$`)
	reCurRON     = regexp.MustCompile(`(?i)(?:^|[^a-zа-яёîâșțăşţ])ron(?:$|[^a-zа-яёîâșțăşţ])`)
	reCurUAH     = regexp.MustCompile(`(?i)(?:^|[^a-zа-яёîâșțăşţ])(uah|грн)(?:$|[^a-zа-яёîâșțăşţ])`)
	reCurKZT     = regexp.MustCompile(`(?i)(?:^|[^a-zа-яёîâșțăşţ])(kzt|тенге)(?:$|[^a-zа-яёîâșțăşţ])`)
	reCurBYN     = regexp.MustCompile(`(?i)(?:^|[^a-zа-яёîâșțăşţ])byn(?:$|[^a-zа-яёîâșțăşţ])`)
	reCurCode498 = regexp.MustCompile(`(?i)(?:валют[аы]|valut[aă]|код(?:\s+валюты)?|currency)[:\s\-]*498\b`)
	reCurCode643 = regexp.MustCompile(`(?i)(?:валют[аы]|код(?:\s+валюты)?|currency)[:\s\-]*643\b`)
)

func detectAlgoDocType(text, filename string) DocType {
	low := strings.ToLower(text)
	switch {
	case strings.Contains(low, "универсальный передаточный документ") ||
		regexp.MustCompile(`(?i)(^|\s)упд(\s|№|$)`).MatchString(low):
		return DocTypeUPD
	case reAlgoFiscalInvoice.MatchString(low):
		return DocTypeFiscalInvoice
	case reAlgoRequisition.MatchString(low):
		return DocTypeRequisition
	case reAlgoIncomingWaybill.MatchString(low):
		return DocTypeIncomingWaybill
	case reAlgoOutgoingWaybill.MatchString(low):
		return DocTypeOutgoingWaybill
	case strings.Contains(low, "торг-12") || strings.Contains(low, "товарная накладная"):
		return DocTypeTORG12
	case strings.Contains(low, "счет-фактура") || strings.Contains(low, "счёт-фактура"):
		return DocTypeInvoiceVAT
	case strings.Contains(low, "счет на оплату") || strings.Contains(low, "счёт на оплату") ||
		reAlgoContFactura.MatchString(low):
		return DocTypeInvoice
	case strings.Contains(low, "платежное поручение") || strings.Contains(low, "платёжное поручение") ||
		reAlgoPaymentRO.MatchString(low):
		return DocTypePaymentOrder
	case strings.Contains(low, "кассовый чек") || (strings.Contains(low, "ккт") && strings.Contains(low, "фн")) ||
		reAlgoCashRO.MatchString(low):
		return DocTypeCashReceipt
	case reAlgoActDoc.MatchString(low):
		return DocTypeAct
	}
	lowName := strings.ToLower(filename)
	switch {
	case strings.Contains(lowName, "fiscal") || strings.Contains(lowName, "nalogov") || strings.Contains(lowName, "ff_"):
		return DocTypeFiscalInvoice
	case strings.Contains(lowName, "trebov") || strings.Contains(lowName, "требов") || strings.Contains(lowName, "requisition"):
		return DocTypeRequisition
	case strings.Contains(lowName, "prihod") || strings.Contains(lowName, "приход"):
		return DocTypeIncomingWaybill
	case strings.Contains(lowName, "rashod") || strings.Contains(lowName, "расход"):
		return DocTypeOutgoingWaybill
	case strings.Contains(lowName, "upd") || strings.Contains(lowName, "упд"):
		return DocTypeUPD
	case strings.Contains(lowName, "torg") || strings.Contains(lowName, "торг"):
		return DocTypeTORG12
	case strings.Contains(lowName, "schet") || strings.Contains(lowName, "invoice") || strings.Contains(lowName, "счет") || strings.Contains(lowName, "factura"):
		return DocTypeInvoice
	case strings.Contains(lowName, "act") || strings.Contains(lowName, "акт"):
		return DocTypeAct
	}
	return DocTypeOther
}

func detectAlgoCurrency(text string) string {
	return detectAlgoCurrencyForProfile(text, ProfileRU)
}

func detectAlgoCurrencyForProfile(text, profile string) string {
	switch {
	case reCurMDL.MatchString(text) || reCurCode498.MatchString(text):
		return "MDL"
	case reCurRUB.MatchString(text) || reCurCode643.MatchString(text) || reCurPMRHint.MatchString(text):
		return "RUB"
	case reCurEUR.MatchString(text):
		return "EUR"
	case reCurUSD.MatchString(text):
		return "USD"
	case reCurRON.MatchString(text):
		return "RON"
	case reCurUAH.MatchString(text):
		return "UAH"
	case reCurKZT.MatchString(text):
		return "KZT"
	case reCurBYN.MatchString(text):
		return "BYN"
	default:
		if normalizeProfileOrDefault(profile) == ProfileRU {
			return "RUB"
		}
		return ""
	}
}

var (
	reDocNumDate    = regexp.MustCompile(`(?i)(?:сч[её]т(?:-фактура|\s+на\s+оплату)?|упд|(?:налоговая\s+)?накладная|акт|документ|поручение|invoice|factur[aă](?:\s+fiscal[aă])?|ordin\s+de\s+plat[aă]|act\s+de\s+[a-zîâșțăşţ\-]+)?\s*(?:seria\s+[A-Za-z0-9\-]+\s+)?(?:№|N|Nr\.?|No\.?|#)\s*([A-Za-zА-Яа-я0-9][A-Za-zА-Яа-я0-9\-/\.]{0,24})\s+(?:от|din|dated?)\s+[«"']?(\d{1,2}[\./\-]\d{1,2}[\./\-]\d{2,4}|\d{4}-\d{2}-\d{2}|[«"']?\d{1,2}[»"']?\s+\d{1,2}\s+\d{4}(?:\s*г\.?)?|\d{1,2}\s+[a-zа-яёîâșțăşţ]+\s+\d{2,4})[»"']?`)
	reReqTitleNum   = regexp.MustCompile(`(?i)(?:накладная\s*\(?\s*требование\s*\)?|требование[\s\-]+накладная)\s*(?:№|N|Nr\.?|No\.?|#)\s*([A-Za-zА-Яа-я0-9][A-Za-zА-Яа-я0-9\-/\. ]{0,18}?)(?:\s+(?:от|din|dated?)\b|\s*$)`)
	reBaseInLine    = regexp.MustCompile(`(?i)^\s*(?:приходн(?:ая|ой)(?:\s+накладн(?:ая|ой))?|документ[- ]?основание)\s*(?:№|N|Nr\.?|#)`)
	reTORG12NumDate = regexp.MustCompile(`(?i)(?:товарная\s+накладная|номер\s+документа)\D{0,25}?([A-Za-zА-Яа-я0-9][A-Za-zА-Яа-я0-9\-/]{0,24})\s+(\d{2}\.\d{2}\.\d{4}|\d{4}-\d{2}-\d{2}|\d{1,2}\s+[а-яА-ЯёЁ]+\s+\d{4})`)
	reNumOnly       = regexp.MustCompile(`(?i)(?:№|Nr\.?|номер\s+документа[:\s]*|invoice\s+(?:no\.?|#))\s*([A-Za-zА-Яа-я0-9][A-Za-zА-Яа-я0-9\-/]{0,24})`)
	reDateNum       = regexp.MustCompile(`\b(\d{1,2}\.\d{1,2}\.(?:\d{4}|\d{2})|\d{4}-\d{2}-\d{2}|\d{1,2}/\d{1,2}/\d{2,4})\b`)
	reDateSpacedQ   = regexp.MustCompile(`[«"']\s*(\d{1,2})\s*[»"']\s*(\d{1,2})\s+(\d{4})(?:\s*г\.?)?`)
	reDateSpacedNum = regexp.MustCompile(`\b(\d{1,2})\s+(\d{1,2})\s+(\d{4})\s*(?:г\.?)?(?:\b|$)`)
	reDateRuText    = regexp.MustCompile(`(?i)[«"']?(\d{1,2})[»"']?\s+(январ[яь]|феврал[яь]|март[а]?|апрел[яь]|ма[яй]|июн[яь]|июл[яь]|август[а]?|сентябр[яь]|октябр[яь]|ноябр[яь]|декабр[яь]|ianuarie|februarie|martie|aprilie|mai|iunie|iulie|august|septembrie|octombrie|noiembrie|decembrie)\s+(\d{4})`)
)

func extractAlgoNumberAndDate(lines []string, tables [][][]string) (number, date string) {
	return extractAlgoNumberAndDateForDocType(lines, tables, DocTypeOther)
}

func extractAlgoNumberAndDateForDocType(lines []string, tables [][][]string, docType DocType) (number, date string) {
	// Сначала ищем «№ X от DATE» или «ТОВАРНАЯ НАКЛАДНАЯ X DATE» в заголовке.
	limit := len(lines)
	if limit > 40 {
		limit = 40
	}
	if docType == DocTypeRequisition {
		for _, line := range lines[:limit] {
			if m := reReqTitleNum.FindStringSubmatch(line); len(m) == 2 {
				cand := strings.TrimSpace(reMultiSpace.ReplaceAllString(strings.TrimRight(m[1], ".,;"), " "))
				if cand != "" && len(cand) <= 20 && !isFormCodeNumber(cand) {
					number = cand
					break
				}
			}
		}
	}
	for i, line := range lines[:limit] {
		low := strings.ToLower(line)
		// Пропускаем строки про договор, доверенность, ТТН, форму Постановления или документ-основание требования.
		if strings.Contains(low, "договор") || strings.Contains(low, "постановлен") || strings.Contains(low, "окуд") ||
			strings.Contains(low, "доверенност") || strings.Contains(low, "транспортн") ||
			(docType == DocTypeRequisition && reBaseInLine.MatchString(line)) {
			continue
		}
		if m := reDocNumDate.FindStringSubmatch(line); len(m) == 3 {
			num := strings.TrimSpace(strings.TrimRight(m[1], ".,;"))
			dt := parseAlgoDate(m[2])
			if num != "" && dt != "" {
				if number != "" && docType == DocTypeRequisition {
					return number, dt
				}
				return num, dt
			}
		}
		if m := reTORG12NumDate.FindStringSubmatch(line); len(m) == 3 {
			num := strings.TrimSpace(strings.TrimRight(m[1], ".,;"))
			dt := parseAlgoDate(m[2])
			if num != "" && dt != "" && !isFormCodeNumber(num) {
				if number != "" && docType == DocTypeRequisition {
					return number, dt
				}
				return num, dt
			}
		}
		if strings.Contains(low, "номер документа") && strings.Contains(low, "дата") && i+1 < len(lines) {
			if m := reTORG12NumDate.FindStringSubmatch("номер документа " + lines[i+1]); len(m) == 3 {
				num := strings.TrimSpace(strings.TrimRight(m[1], ".,;"))
				dt := parseAlgoDate(m[2])
				if num != "" && dt != "" && !isFormCodeNumber(num) {
					if number != "" && docType == DocTypeRequisition {
						return number, dt
					}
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
			strings.Contains(low, "инн") || strings.Contains(low, "окпо") || strings.Contains(low, "окуд") ||
			strings.Contains(low, "корпус") || strings.Contains(low, "кабинет") || strings.Contains(low, "через кого") {
			continue
		}
		if docType == DocTypeRequisition && reBaseInLine.MatchString(line) {
			if date == "" {
				stripped := reReqBaseDoc.ReplaceAllString(line, " ")
				date = parseAlgoDate(stripped)
			}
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
	if m := reDateSpacedQ.FindStringSubmatch(s); len(m) == 4 {
		day, _ := strconv.Atoi(m[1])
		mon, _ := strconv.Atoi(m[2])
		year, _ := strconv.Atoi(m[3])
		if day >= 1 && day <= 31 && mon >= 1 && mon <= 12 && year >= 1990 && year <= 2100 {
			return fmt.Sprintf("%04d-%02d-%02d", year, mon, day)
		}
	}
	if m := reDateNum.FindStringSubmatch(s); len(m) == 2 {
		return normalizeDate(m[1])
	}
	if m := reDateRuText.FindStringSubmatch(s); len(m) == 4 {
		day, _ := strconv.Atoi(m[1])
		year, _ := strconv.Atoi(m[3])
		mon := ruOrRoMonthNumber(m[2])
		if day >= 1 && day <= 31 && mon >= 1 && mon <= 12 && year >= 1990 && year <= 2100 {
			return fmt.Sprintf("%04d-%02d-%02d", year, mon, day)
		}
	}
	if m := reDateSpacedNum.FindStringSubmatch(s); len(m) == 4 {
		day, _ := strconv.Atoi(m[1])
		mon, _ := strconv.Atoi(m[2])
		year, _ := strconv.Atoi(m[3])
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

var (
	reContract           = regexp.MustCompile(`(?i)(?:основание|договор)\s*(?:\(\s*цель\s*\))?\s*[:\-]?\s*(.+)`)
	reReqBaseDoc         = regexp.MustCompile(`(?i)(?:приходн(?:ая|ой)(?:\s+накладн(?:ая|ой))?|документ[- ]?основание)\s*[:\-]?\s*(?:№|N|Nr\.?)?\s*([A-Za-zА-Яа-я0-9][A-Za-zА-Яа-я0-9\-/]{1,24}(?:\s+от\s+\d{1,2}[\./\-]\d{1,2}[\./\-]\d{2,4})?)`)
	reReqPurpose         = regexp.MustCompile(`(?i)(?:назначение|основание)\s*(?:\(\s*цель\s*\))?\s*[:\-]\s*(.+)$`)
	reReqIssuedBy        = regexp.MustCompile(`(?i)(?:сдал\s*(?:\(\s*выдал\s*\))?|выдал)\s*[:\-]?\s*(.*)$`)
	reReqRecipient       = regexp.MustCompile(`(?i)^\s*(?:кому|получатель|через\s+кого)\s*[:\-]\s*(.*)$`)
	reReqPhoneInline     = regexp.MustCompile(`(?i)\(?\s*тел\.?\s*[:\.]?\s*([0-9\+\-\(\) ]{3,20})\)?`)
	reReqDeptKeyword     = regexp.MustCompile(`(?i)(?:корпус|отдел\b|отделени|цех\b|управлен|ухс\b|ахч\b|деканат|факультет|лаборатор|кафедр|служба|общежит|участок|филиал|библиотек|столов|склад|бюро|сектор)`)
	rePersonFullName     = regexp.MustCompile(`^[А-ЯЁ][а-яё\-]+(?:\s+[А-ЯЁ][а-яё\-]+){1,2}$|^[А-ЯЁ][а-яё\-]+\s+[А-ЯЁ]\.(?:\s*[А-ЯЁ]\.)?$`)
	reReqStopRecipient   = regexp.MustCompile(`(?i)(?:раздел|источник|учрежден|наименование|принял|сдал|выдал|итого|назначение|основание)`)
)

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
		if strings.Contains(low, "договор") || strings.Contains(low, "основание:") || strings.Contains(low, "основание (цель):") {
			if m := reContract.FindStringSubmatch(line); len(m) == 2 {
				val := strings.TrimSpace(m[1])
				if val == "" || val == ":" || strings.EqualFold(val, "(цель):") || strings.EqualFold(val, "(цель)") ||
					strings.EqualFold(val, "без договора") {
					continue
				}
				if runes := []rune(val); len(runes) > 120 {
					val = string(runes[:120])
				}
				if strings.HasPrefix(strings.ToLower(line), "договор") && !strings.HasPrefix(strings.ToLower(val), "договор") {
					return "Договор " + val
				}
				return val
			}
		}
	}
	return ""
}

func extractAlgoRequisitionHeader(hdr *Header, lines []string, _ [][][]string) {
	if hdr == nil {
		return
	}
	isReq := hdr.DocType == DocTypeRequisition || hdr.DocType == DocTypeOutgoingWaybill
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if hdr.BaseDocument == "" {
			if m := reReqBaseDoc.FindStringSubmatch(trimmed); len(m) == 2 {
				baseVal := strings.TrimSpace(m[1])
				isSelfIncoming := hdr.DocType == DocTypeIncomingWaybill && strings.Contains(strings.ToLower(trimmed), "приходн")
				if !isSelfIncoming && !strings.EqualFold(baseVal, strings.TrimSpace(hdr.Number)) {
					if strings.Contains(strings.ToLower(trimmed), "приходн") {
						hdr.BaseDocument = "Приходная № " + baseVal
					} else {
						hdr.BaseDocument = baseVal
					}
				}
			}
		}
		if !isReq {
			continue
		}
		if hdr.PaymentPurpose == "" {
			if m := reReqPurpose.FindStringSubmatch(trimmed); len(m) == 2 {
				val := strings.TrimSpace(m[1])
				// Отсекаем приклеенную справа дату/основание при OCR в одну строку.
				if idx := strings.Index(strings.ToLower(val), "приходн"); idx > 0 {
					val = strings.TrimSpace(val[:idx])
				}
				if val != "" && val != "-" && val != "—" {
					hdr.PaymentPurpose = val
				}
			}
		}
		if hdr.IssuedBy == "" {
			if m := reReqIssuedBy.FindStringSubmatch(trimmed); len(m) == 2 {
				cand := strings.TrimSpace(m[1])
				if idx := strings.Index(strings.ToLower(cand), "принял"); idx >= 0 {
					cand = strings.TrimSpace(cand[:idx])
				}
				if cand == "" && i+1 < len(lines) {
					next := strings.TrimSpace(lines[i+1])
					if rePersonFullName.MatchString(next) && !reReqStopRecipient.MatchString(next) {
						cand = next
					}
				}
				cand = strings.Trim(cand, "_ ")
				if cand != "" && !strings.Contains(strings.ToLower(cand), "подпись") {
					hdr.IssuedBy = cand
				}
			}
		}
		if m := reReqRecipient.FindStringSubmatch(trimmed); len(m) == 2 {
			var block []string
			if first := strings.TrimSpace(m[1]); first != "" {
				block = append(block, first)
			}
			for j := i + 1; j < len(lines) && j <= i+3; j++ {
				nxt := strings.TrimSpace(lines[j])
				if nxt == "" || reReqStopRecipient.MatchString(nxt) {
					break
				}
				if reReqRecipient.MatchString(nxt) {
					break
				}
				block = append(block, nxt)
			}
			for _, seg := range block {
				if pm := reReqPhoneInline.FindStringSubmatch(seg); len(pm) == 2 {
					if hdr.Phone == "" {
						hdr.Phone = strings.TrimSpace(strings.Trim(pm[1], "() "))
					}
					seg = strings.TrimSpace(reReqPhoneInline.ReplaceAllString(seg, ""))
				}
				if idx := strings.Index(strings.ToLower(seg), "приходн"); idx > 0 {
					seg = strings.TrimSpace(seg[:idx])
				}
				if idx := strings.Index(strings.ToLower(seg), "20"); idx > 0 && idx < len(seg)-4 {
					if reDateRuText.MatchString(seg[idx:]) || reDateNum.MatchString(seg[idx:]) {
						seg = strings.TrimSpace(seg[:idx])
					}
				}
				// Разбиваем строку вида "Учебный корпус №3 / Бакалина Елена Анатольевна" или "Учебный корпус №3  Бакалина Елена Анатольевна"
				parts := regexp.MustCompile(`\s{2,}|\s*[;/|]\s*`).Split(seg, -1)
				for _, part := range parts {
					p := strings.TrimSpace(part)
					if p == "" {
						continue
					}
					switch {
					case reReqDeptKeyword.MatchString(p):
						if hdr.Department == "" {
							hdr.Department = p
						}
					case rePersonFullName.MatchString(p):
						if hdr.MOL == "" {
							hdr.MOL = p
						}
					case hdr.Department == "" && !strings.Contains(strings.ToLower(p), "тел"):
						// Если без ключевого слова: например "УХС" или имя получателя.
						if len([]rune(p)) <= 80 && !strings.ContainsAny(p, "0123456789") && strings.Count(p, " ") >= 1 {
							if hdr.MOL == "" {
								hdr.MOL = p
							}
						}
					}
				}
			}
		}
	}
}

// ── 3. Контрагенты (Продавец / Покупатель) ─────────────────────────────────

var (
	reINNKPP    = regexp.MustCompile(`(?i)инн(?:\s*/\s*кпп)?[^0-9]{0,12}(\d{10,12})\s*[/\\]\s*(\d{9})`)
	reINN       = regexp.MustCompile(`(?i)инн[^0-9]{0,10}(\d{10,19})`)
	rePMRFK     = regexp.MustCompile(`(?i)(?:ф\.?\s*/?\s*к\.?|фи[хк]\.?|фискальн\S*\s+код)\s*[:№#]?\s*(\d{8,13})`)
	reIDNO      = regexp.MustCompile(`(?i)(?:idno|cod\s*fiscal|c/?f\.?|c\.f\.|фискальн\S*\s+код|inn)[^0-9]{0,12}(\d{13,15})`)
	reKPP       = regexp.MustCompile(`(?i)кпп[^0-9]{0,10}(\d{9})`)
	reBIK       = regexp.MustCompile(`(?i)бик[^0-9]{0,10}(\d{9})`)
	reBICSwift  = regexp.MustCompile(`(?i)(?:bic|swift|cod\s+bancar|мфо)\s*[:№]?\s*([A-Za-z]{6}[A-Za-z0-9]{2}(?:[A-Za-z0-9]{3})?)\b`)
	reIBAN      = regexp.MustCompile(`(?i)(?:iban|cont(?:\s+banc\.?)?|р/с|сч\.?\s*№)?[:\s]*?(MD\s*\d{2}(?:[\s\-]?[A-Za-z0-9]){20})\b`)
	reAcc       = regexp.MustCompile(`(?i)(?:р/с|р\.с\.|расч[её]тн\S*\s+сч\S*|сч\.?\s*№)[^0-9]{0,10}(\d{20})`)
	reOGRN      = regexp.MustCompile(`(?i)огрн\S*[^0-9]{0,10}(\d{13,15})`)
	reOrg       = regexp.MustCompile(`(?i)((?:ООО|ЗАО|ОАО|ПАО|АО|ИП|ФГУП|МУП|ГБУ|НКО|ГОУ|ПГУ|ГУ|ГУП|МОУ|ФГБОУ|S\.?R\.?L\.?|S\.?A\.?|Î\.?I\.?|Î\.?S\.?|I\.?I\.?|ÎCS|ICS|S\.?C\.?|Общество с ограниченной ответственностью|Индивидуальный предприниматель)\s+[^,\t|;\n]{2,80})`)
	reOrgSuffix = regexp.MustCompile(`(?i)([^\t\n,;:|]{2,60}\s+(?:ООО|ЗАО|ОАО|ПАО|АО))(?:\b|,|$)`)
)

func mergeCounterparty(dst *Counterparty, src Counterparty) {
	if src.Name != "" && strings.EqualFold(strings.TrimSpace(src.Name), "он же") {
		src.Name = ""
	}
	if dst.Name == "" {
		dst.Name = src.Name
	}
	if dst.INN == "" {
		dst.INN = src.INN
	}
	if dst.KPP == "" {
		dst.KPP = src.KPP
	}
	if dst.OGRN == "" {
		dst.OGRN = src.OGRN
	}
	if dst.Account == "" {
		dst.Account = src.Account
	}
	if dst.BIK == "" {
		dst.BIK = src.BIK
	}
	if dst.BankName == "" {
		dst.BankName = src.BankName
	}
	if dst.Address == "" {
		dst.Address = src.Address
	}
}

func extractAlgoCounterparties(docType DocType, lines []string, tables [][][]string) (seller, buyer Counterparty) {
	return extractAlgoCounterpartiesWithProfile(docType, lines, tables, ProfileRU)
}

func extractAlgoCounterpartiesWithProfile(docType DocType, lines []string, tables [][][]string, profile string) (seller, buyer Counterparty) {
	sellerLabels := []string{"поставщик", "продавец", "продавц", "исполнител", "furnizor", "vânzător", "vanzator", "vînzător", "vinzator", "prestator"}
	buyerLabels := []string{"покупател", "заказчик", "плательщик", "платеншик", "плательшик", "cumpărător", "cumparator", "beneficiar", "plătitor", "platitor", "achizitor"}
	payeeLabels := []string{"получател", "популятел"}

	var primarySeller, shipper, payee, primaryBuyer, consignee Counterparty

	fillFromSegment := func(cp *Counterparty, seg string) {
		if cp.INN == "" {
			if m := reIDNO.FindStringSubmatch(seg); len(m) == 2 && len(m[1]) == 13 && ValidateIDNO(m[1]) == nil {
				cp.INN = m[1]
			}
		}
		if cp.INN == "" {
			if m := rePMRFK.FindStringSubmatch(seg); len(m) == 2 && ValidatePMRFiscalCode(m[1]) == nil {
				cp.INN = m[1]
			}
		}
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
		if cp.KPP == "" && profile != ProfileMD {
			if m := reKPP.FindStringSubmatch(seg); len(m) == 2 {
				cp.KPP = m[1]
			}
		}
		if cp.BIK == "" {
			if m := reBICSwift.FindStringSubmatch(seg); len(m) == 2 && ValidateBICSwift(m[1]) == nil {
				cp.BIK = strings.ToUpper(m[1])
			} else if m := reBIK.FindStringSubmatch(seg); len(m) == 2 {
				cp.BIK = m[1]
			}
		}
		if cp.Account == "" {
			if m := reIBAN.FindStringSubmatch(seg); len(m) == 2 {
				iban := NormalizeIBAN(m[1])
				if len(iban) == 24 && strings.HasPrefix(iban, "MD") {
					cp.Account = iban
				}
			}
		}
		if cp.Account == "" && profile != ProfileMD {
			if m := reAcc.FindStringSubmatch(seg); len(m) == 2 {
				cp.Account = m[1]
			}
		}
		if cp.OGRN == "" && profile != ProfileMD {
			if m := reOGRN.FindStringSubmatch(seg); len(m) == 2 {
				cp.OGRN = m[1]
			}
		}
		if cp.Name == "" {
			cp.Name = pickNonBankOrgName(seg)
		}
	}

	classifyRole := func(low string) (isSeller, isShipper, isPayee, isBuyer, isConsignee, isBankHeader bool) {
		if isTermsNotPartyHeader(low) {
			return false, false, false, false, false, false
		}
		isConsignee = strings.Contains(low, "грузополучател") || strings.Contains(low, "грузопополучател")
		isShipper = strings.Contains(low, "грузоотправител")
		isBankHeader = strings.Contains(low, "банк получател") || strings.Contains(low, "банк отправител") || strings.Contains(low, "банк плательщик")
		if isBankHeader {
			return false, false, false, false, false, true
		}
		isSeller = hasAnyLabel(low, sellerLabels)
		isBuyer = hasAnyLabel(low, buyerLabels)
		if !isBuyer && docType != DocTypeRequisition &&
			strings.Contains(low, "отпущено") &&
			!strings.Contains(low, "колич") && !strings.Contains(low, "кол-во") &&
			!strings.Contains(low, "затреб") && !strings.Contains(low, "запрос") &&
			!strings.Contains(low, "цена") && !strings.Contains(low, "сумма") {
			isBuyer = true
		}
		isPayee = !isSeller && !isBuyer && !isConsignee && !isShipper && hasAnyLabel(low, payeeLabels)
		return
	}

	assignSegment := func(line string, prevLines []string, seg string, afterLabel string) {
		low := strings.ToLower(line)
		isSeller, isShipper, isPayee, isBuyer, isConsignee, isBankHeader := classifyRole(low)
		if isBankHeader || (!isSeller && !isShipper && !isPayee && !isBuyer && !isConsignee) {
			return
		}
		var target *Counterparty
		switch {
		case isSeller:
			target = &primarySeller
		case isBuyer:
			target = &primaryBuyer
		case isPayee:
			target = &payee
		case isShipper:
			target = &shipper
		case isConsignee:
			target = &consignee
		}
		if target == nil {
			return
		}
		fillFromSegment(target, seg)
		for b := len(prevLines) - 1; b >= 0 && b >= len(prevLines)-3; b-- {
			bLow := strings.ToLower(prevLines[b])
			if isSeller || isShipper || isPayee {
				if hasAnyLabel(bLow, buyerLabels) || strings.Contains(bLow, "грузополучател") || strings.Contains(bLow, "образец") || strings.Contains(bLow, "окуд") {
					break
				}
			} else {
				if hasAnyLabel(bLow, sellerLabels) || hasAnyLabel(bLow, payeeLabels) ||
					strings.Contains(bLow, "банк получател") || strings.Contains(bLow, "грузоотправител") ||
					strings.Contains(bLow, "образец") || reDocNumDate.MatchString(prevLines[b]) ||
					strings.Contains(bLow, "вид деятельности") || strings.Contains(bLow, "окдп") || strings.Contains(bLow, "структурное подразделение") {
					break
				}
			}
			fillFromSegment(target, prevLines[b])
		}
		if target.Account == "" && len(prevLines) > 0 {
			prevLow := strings.ToLower(prevLines[len(prevLines)-1])
			prevIsOtherOrHeader := reDocNumDate.MatchString(prevLines[len(prevLines)-1])
			if isSeller || isShipper || isPayee {
				prevIsOtherOrHeader = prevIsOtherOrHeader || hasAnyLabel(prevLow, buyerLabels) || strings.Contains(prevLow, "грузополучател")
			} else {
				prevIsOtherOrHeader = prevIsOtherOrHeader || hasAnyLabel(prevLow, sellerLabels) || hasAnyLabel(prevLow, payeeLabels) || strings.Contains(prevLow, "банк получател") || strings.Contains(prevLow, "грузоотправител")
			}
			if !prevIsOtherOrHeader {
				joined := prevLines[len(prevLines)-1] + " " + stripRoleWord(line)
				if m := reAcc.FindStringSubmatch(joined); len(m) == 2 {
					target.Account = m[1]
				}
			}
		}
		if target.Name == "" && afterLabel != "" && !strings.EqualFold(afterLabel, "он же") {
			target.Name = cleanOrgName(afterLabel)
		}
	}

	// Сначала разбираем табличные ячейки (HTML / Markdown / TSV), чтобы в двухколоночных
	// шапках УПД/ТОРГ-12 продавец слева не поглощал реквизиты покупателя справа.
	for _, tbl := range tables {
		for rIdx, row := range tbl {
			for cIdx, cell := range row {
				cLow := strings.ToLower(strings.TrimSpace(cell))
				if cLow == "" {
					continue
				}
				s, sh, py, b, cs, bank := classifyRole(cLow)
				if bank || (!s && !sh && !py && !b && !cs) {
					continue
				}
				seg := cell
				if cIdx+1 < len(row) && strings.TrimSpace(row[cIdx+1]) != "" {
					nS, nSh, nPy, nB, nCs, nBank := classifyRole(strings.ToLower(row[cIdx+1]))
					if !nS && !nSh && !nPy && !nB && !nCs && !nBank {
						seg += " " + row[cIdx+1]
					}
				} else if rIdx+1 < len(tbl) && cIdx < len(tbl[rIdx+1]) && strings.TrimSpace(tbl[rIdx+1][cIdx]) != "" {
					nS, nSh, nPy, nB, nCs, nBank := classifyRole(strings.ToLower(tbl[rIdx+1][cIdx]))
					if !nS && !nSh && !nPy && !nB && !nCs && !nBank {
						seg += " " + tbl[rIdx+1][cIdx]
					}
				}
				after := extractAfterRoleLabel(seg)
				if after == "" && strings.TrimSpace(seg) != strings.TrimSpace(cell) && cIdx+1 < len(row) {
					after = strings.TrimSpace(row[cIdx+1])
				}
				assignSegment(cell, nil, seg, after)
			}
		}
	}

	// Далее ищем по строкам текста (с разбивкой табличных строк по \t, чтобы две роли на одной строке не смешивались).
	for i, line := range lines {
		var prev []string
		if i > 0 {
			lo := i - 3
			if lo < 0 {
				lo = 0
			}
			prev = lines[lo:i]
		}
		if strings.Contains(line, "\t") {
			cols := strings.Split(line, "\t")
			roleCols := 0
			for _, col := range cols {
				s, sh, py, b, cs, bank := classifyRole(strings.ToLower(col))
				if !bank && (s || sh || py || b || cs) {
					roleCols++
				}
			}
			if roleCols >= 2 {
				for _, col := range cols {
					assignSegment(col, nil, col, extractAfterRoleLabel(col))
				}
				continue
			}
		}

		low := strings.ToLower(line)
		s, sh, py, b, cs, bank := classifyRole(low)
		if bank || (!s && !sh && !py && !b && !cs) {
			continue
		}
		seg := line
		if i+1 < len(lines) {
			nextLow := strings.ToLower(lines[i+1])
			nextBelongsToFollowingRole := false
			if i+2 < len(lines) {
				next2Low := strings.ToLower(lines[i+2])
				if hasAnyLabel(next2Low, sellerLabels) || hasAnyLabel(next2Low, buyerLabels) ||
					hasAnyLabel(next2Low, payeeLabels) ||
					strings.Contains(next2Low, "грузополучател") || strings.Contains(next2Low, "грузоотправител") {
					nextBelongsToFollowingRole = true
				}
			}
			if !nextBelongsToFollowingRole &&
				!hasAnyLabel(nextLow, sellerLabels) && !hasAnyLabel(nextLow, buyerLabels) &&
				!hasAnyLabel(nextLow, payeeLabels) &&
				!strings.Contains(nextLow, "грузополучател") && !strings.Contains(nextLow, "грузоотправител") &&
				!strings.Contains(nextLow, "банк получател") && !strings.Contains(nextLow, "наименование") {
				seg += " " + lines[i+1]
			}
		}
		assignSegment(line, prev, seg, extractAfterRoleLabel(line))
	}

	mergeCounterparty(&seller, primarySeller)
	payeeLooksLikeSeller := docType == DocTypePaymentOrder || docType == DocTypeInvoice ||
		payee.Account != "" || payee.BIK != "" ||
		(seller.Name == "" && seller.INN == "" && (payee.INN == "" || payee.INN != primaryBuyer.INN))
	if payeeLooksLikeSeller {
		mergeCounterparty(&seller, payee)
	}
	mergeCounterparty(&seller, shipper)

	mergeCounterparty(&buyer, primaryBuyer)
	if !payeeLooksLikeSeller {
		mergeCounterparty(&buyer, payee)
	}
	mergeCounterparty(&buyer, consignee)

	// Также проверяем банковскую шапку (БИК / р/с продавца в счёте на оплату РФ).
	fullHead := strings.Join(lines[:minInt(len(lines), 35)], "\n")
	if profile != ProfileMD {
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
	}

	// В документах ПМР без слова «Поставщик:» (напр. «ООО Краски ф.к. ...» в самом верху бланка)
	// собираем шапку до заголовка документа/покупателя как продавца (кроме внутренних требований).
	if docType != DocTypeRequisition && seller.Name == "" && seller.INN == "" {
		var topHead []string
		for _, line := range lines[:minInt(len(lines), 15)] {
			low := strings.ToLower(strings.TrimSpace(line))
			if low == "" {
				continue
			}
			if hasAnyLabel(low, buyerLabels) || strings.Contains(low, "отпущено") ||
				reAlgoOutgoingWaybill.MatchString(low) || reAlgoIncomingWaybill.MatchString(low) ||
				strings.Contains(low, "счет-фактура") || strings.Contains(low, "счёт-фактура") ||
				strings.Contains(low, "счет на оплату") || strings.Contains(low, "счёт на оплату") ||
				strings.HasPrefix(low, "счет №") || strings.HasPrefix(low, "счёт №") ||
				strings.HasPrefix(low, "<table") || strings.Contains(low, "наименование") {
				break
			}
			topHead = append(topHead, line)
		}
		if len(topHead) > 0 {
			fillFromSegment(&seller, strings.Join(topHead, "\n"))
		}
	}

	// Фолбэк для ИНН/IDNO: если продавец/покупатель остались без кода, берём первые два валидных кода из шапки
	// (кроме внутренних накладных-требований, где не должно подставляться два внешних контрагента).
	if docType != DocTypeRequisition && (seller.INN == "" || buyer.INN == "") {
		var codes []string
		if profile == ProfileMD {
			codes = collectValidIDNOs(fullHead)
		} else {
			codes = collectValidINNs(fullHead)
		}
		for _, code := range codes {
			if seller.INN == "" {
				seller.INN = code
			} else if buyer.INN == "" && code != seller.INN {
				buyer.INN = code
			}
		}
	}

	// Фолбэк для имён организаций: сперва ищем имя прямо на строке найденного ИНН/ф.к. (поддерживает и «Тиркабель ООО»).
	if docType != DocTypeRequisition && (seller.Name == "" || buyer.Name == "") {
		findNameForINN := func(inn string) string {
			if inn == "" {
				return ""
			}
			for _, l := range lines[:minInt(len(lines), 35)] {
				if strings.Contains(l, inn) {
					if n := pickNonBankOrgName(l); n != "" {
						return n
					}
				}
			}
			return ""
		}
		if seller.Name == "" {
			seller.Name = findNameForINN(seller.INN)
		}
		if buyer.Name == "" {
			buyer.Name = findNameForINN(buyer.INN)
		}
	}
	if docType != DocTypeRequisition && (seller.Name == "" || buyer.Name == "") {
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
	if fallback != "" {
		return fallback
	}
	if m := reOrgSuffix.FindStringSubmatch(seg); len(m) == 2 {
		name := cleanOrgName(m[1])
		if name != "" && !strings.Contains(strings.ToLower(name), "банк") {
			return name
		}
	}
	return ""
}

func stripRoleWord(line string) string {
	trimmed := strings.TrimSpace(line)
	low := strings.ToLower(trimmed)
	for _, kw := range []string{"грузоотправитель", "грузополучатель", "поставщик", "плательщик", "покупатель", "продавец", "отпущено", "furnizor", "cumpărător", "cumparator"} {
		if strings.HasPrefix(low, kw) {
			return strings.TrimSpace(trimmed[len(kw):])
		}
	}
	return line
}

func trimTrailingRequisiteMarkers(s string) string {
	low := strings.ToLower(s)
	cut := len(s)
	for _, marker := range []string{
		"инн", "кпп", "idno", "cod fiscal", "фискальный код",
		"ф.к", "ф/к", "c/f", "c.f.", "iban", "бик", "bic", "swift",
		"р/с", ", ул", " ул.", " адрес", " тел.",
	} {
		if pos := strings.Index(low, marker); pos > 0 && pos < cut {
			cut = pos
		}
	}
	return strings.TrimRight(strings.TrimSpace(s[:cut]), ",;:- ")
}

func extractAfterRoleLabel(line string) string {
	idx := strings.IndexByte(line, ':')
	if idx < 0 {
		stripped := stripRoleWord(line)
		if len(stripped) < len(strings.TrimSpace(line)) {
			return trimTrailingRequisiteMarkers(stripped)
		}
		return ""
	}
	if idx+1 >= len(line) {
		return ""
	}
	rest := strings.TrimSpace(line[idx+1:])
	if pos := strings.IndexByte(rest, '\t'); pos > 0 {
		rest = strings.TrimSpace(rest[:pos])
	}
	return trimTrailingRequisiteMarkers(rest)
}

func cleanOrgName(s string) string {
	s = trimTrailingRequisiteMarkers(strings.TrimSpace(s))
	return fixCyrillicHomoglyphs(strings.TrimRight(strings.TrimSpace(s), ",;:- "))
}

var reAnyIDNO = regexp.MustCompile(`\b\d{13}\b`)

func collectValidIDNOs(text string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, cand := range reAnyIDNO.FindAllString(text, -1) {
		if !seen[cand] && ValidateIDNO(cand) == nil {
			seen[cand] = true
			out = append(out, cand)
		}
	}
	return out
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
	pmrCtx := hasPMRFiscalContext(nil, text)
	for _, m := range rePMRFK.FindAllStringSubmatch(text, -1) {
		cand := m[1]
		if !seen[cand] && ValidatePMRFiscalCode(cand) == nil {
			seen[cand] = true
			out = append(out, cand)
		}
	}
	for _, m := range reAnyINN.FindAllStringSubmatch(text, -1) {
		cand := m[1]
		if !seen[cand] && (ValidateINN(cand) == nil || (pmrCtx && ValidatePMRFiscalCode(cand) == nil)) {
			seen[cand] = true
			out = append(out, cand)
		}
	}
	return out
}

// ── 4. Табличная часть (позиции) ───────────────────────────────────────────

type colMap struct {
	lineNo       int
	name         int
	article      int
	unit         int
	quantity     int
	qtyRequested int
	qtyIssued    int
	price        int
	priceKop     int
	vatRate      int
	noVAT        int
	vatAmt       int
	withVAT      int
	genericSum   int
	sumKop       int
}

func newColMap() colMap {
	return colMap{
		lineNo: -1, name: -1, article: -1, unit: -1,
		quantity: -1, qtyRequested: -1, qtyIssued: -1,
		price: -1, priceKop: -1, vatRate: -1,
		noVAT: -1, vatAmt: -1, withVAT: -1,
		genericSum: -1, sumKop: -1,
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
	var allGenSums []decimal.Decimal
	var totals Totals
	hasGrandTotal := false

	activeMap := newColMap()
	hasActiveMap := false

	for _, tbl := range tables {
		items, genSums, tblTotals, tblIsGrand, usedMap, ownHeader := parseItemsFromTableWithInherited(tbl, activeMap, hasActiveMap, len(allItems))
		if ownHeader {
			activeMap = usedMap
			hasActiveMap = true
		}
		if len(items) > 0 {
			allItems = append(allItems, items...)
			allGenSums = append(allGenSums, genSums...)
		}
		hasTblTotals := !tblTotals.TotalWithVAT.IsZero() || !tblTotals.AmountWithoutVAT.IsZero() || !tblTotals.VATAmount.IsZero() ||
			tblTotals.Origin(FieldTotalWithVAT) == OriginParsed ||
			tblTotals.Origin(FieldAmountWithoutVAT) == OriginParsed ||
			tblTotals.Origin(FieldVATAmount) == OriginParsed
		if hasTblTotals {
			if tblIsGrand {
				if !hasGrandTotal {
					totals = Totals{}
					hasGrandTotal = true
				}
				totals.IsPageSubtotal = false
			}
			if tblIsGrand || !hasGrandTotal {
				if !tblIsGrand && !hasGrandTotal {
					totals.IsPageSubtotal = true
				}
				if tblTotals.Origin(FieldAmountWithoutVAT) == OriginParsed && (!tblTotals.AmountWithoutVAT.IsZero() || totals.Origin(FieldAmountWithoutVAT) != OriginParsed) {
					totals.AmountWithoutVAT = tblTotals.AmountWithoutVAT
					totals.SetOrigin(FieldAmountWithoutVAT, OriginParsed)
				}
				if tblTotals.Origin(FieldVATAmount) == OriginParsed && (!tblTotals.VATAmount.IsZero() || totals.Origin(FieldVATAmount) != OriginParsed) {
					totals.VATAmount = tblTotals.VATAmount
					totals.SetOrigin(FieldVATAmount, OriginParsed)
				}
				if tblTotals.Origin(FieldTotalWithVAT) == OriginParsed && (!tblTotals.TotalWithVAT.IsZero() || totals.Origin(FieldTotalWithVAT) != OriginParsed) {
					totals.TotalWithVAT = tblTotals.TotalWithVAT
					totals.SetOrigin(FieldTotalWithVAT, OriginParsed)
				}
			}
		}
	}

	if len(allItems) > 0 {
		resolveAmbiguousItemsVAT(&allItems, allGenSums, totals, plainLines)
		return allItems, totals
	}

	// Фолбэк для плоского текста без HTML/Markdown/TSV разделителей.
	return parseItemsFromPlainLines(plainLines), Totals{}
}

func resolveAmbiguousItemsVAT(items *[]LineItem, genSums []decimal.Decimal, tableTotals Totals, plainLines []string) {
	if items == nil || len(*items) == 0 {
		return
	}
	docTotals := extractAlgoTotals(plainLines, nil, tableTotals, nil)
	if docTotals.AmountWithoutVAT.IsZero() && docTotals.TotalWithVAT.IsZero() {
		return
	}
	var sumWith, sumNo, sumVAT, sumAmbigGen decimal.Decimal
	for i, it := range *items {
		sumWith = sumWith.Add(it.AmountWithVAT)
		sumNo = sumNo.Add(it.AmountWithoutVAT)
		sumVAT = sumVAT.Add(it.VATAmount)
		if i < len(genSums) {
			sumAmbigGen = sumAmbigGen.Add(genSums[i])
		}
	}
	tol := decimal.NewFromFloat(1.5)
	// Если таблица имеет одну общую колонку «Сумма» (genSums) и её сумма сходится с «Итого без НДС»
	// при положительном НДС в итогах документа — колонка «Сумма» была «Без НДС» (НДС сверху),
	// даже если строковый эвристик предварительно разделил её по формуле «в т.ч.».
	if sumAmbigGen.IsPositive() && docTotals.AmountWithoutVAT.IsPositive() && docTotals.VATAmount.IsPositive() &&
		sumAmbigGen.Sub(docTotals.AmountWithoutVAT).Abs().LessThanOrEqual(tol) &&
		docTotals.TotalWithVAT.Sub(docTotals.AmountWithoutVAT).Abs().GreaterThan(tol) {
		rate := docTotals.VATAmount.Mul(decimal.NewFromInt(100)).Div(docTotals.AmountWithoutVAT).Round(0)
		rateLabel := fmt.Sprintf("%s%%", rate.String())
		list := *items
		keepExistingVAT := sumVAT.IsPositive() && sumVAT.Sub(docTotals.VATAmount).Abs().LessThanOrEqual(tol)
		for i := range list {
			if i >= len(genSums) || !genSums[i].IsPositive() {
				continue
			}
			base := genSums[i]
			itemRate := rate
			if r, isNoVAT, ok := parseVATRate(list[i].VATRate); ok {
				if isNoVAT {
					itemRate = decimal.Zero
				} else {
					itemRate = r
				}
			} else if !keepExistingVAT {
				list[i].VATRate = rateLabel
			}
			list[i].AmountWithoutVAT = base
			list[i].SetOrigin(FieldAmountWithoutVAT, OriginParsed)
			if !keepExistingVAT {
				list[i].VATAmount = base.Mul(itemRate).Div(decimal.NewFromInt(100)).Round(2)
				list[i].SetOrigin(FieldVATAmount, OriginComputed)
			}
			list[i].AmountWithVAT = base.Add(list[i].VATAmount)
			list[i].SetOrigin(FieldAmountWithVAT, OriginComputed)
		}
		*items = list
		return
	}
	// Фолбэк для случаев без сохранённых genSums: sumVAT == 0 и sumWith == docTotals.AmountWithoutVAT.
	if sumVAT.IsZero() && docTotals.AmountWithoutVAT.IsPositive() && docTotals.VATAmount.IsPositive() &&
		sumWith.Sub(docTotals.AmountWithoutVAT).Abs().LessThanOrEqual(tol) &&
		docTotals.TotalWithVAT.Sub(docTotals.AmountWithoutVAT).Abs().GreaterThan(tol) {
		rate := docTotals.VATAmount.Mul(decimal.NewFromInt(100)).Div(docTotals.AmountWithoutVAT).Round(0)
		rateLabel := fmt.Sprintf("%s%%", rate.String())
		list := *items
		for i := range list {
			base := list[i].AmountWithVAT
			baseOrigin := list[i].Origin(FieldAmountWithVAT)
			if list[i].AmountWithoutVAT.IsPositive() {
				base = list[i].AmountWithoutVAT
				baseOrigin = list[i].Origin(FieldAmountWithoutVAT)
			}
			itemRate := rate
			if r, isNoVAT, ok := parseVATRate(list[i].VATRate); ok {
				if isNoVAT {
					itemRate = decimal.Zero
				} else {
					itemRate = r
				}
			} else {
				list[i].VATRate = rateLabel
			}
			list[i].AmountWithoutVAT = base
			if baseOrigin == OriginParsed {
				list[i].SetOrigin(FieldAmountWithoutVAT, OriginParsed)
			} else {
				list[i].SetOrigin(FieldAmountWithoutVAT, OriginComputed)
			}
			list[i].VATAmount = base.Mul(itemRate).Div(decimal.NewFromInt(100)).Round(2)
			list[i].SetOrigin(FieldVATAmount, OriginComputed)
			list[i].AmountWithVAT = base.Add(list[i].VATAmount)
			list[i].SetOrigin(FieldAmountWithVAT, OriginComputed)
		}
		*items = list
		return
	}
	// Если sumWith == docTotals.TotalWithVAT, а sumVAT == 0 и в итогах документа НДС > 0 — распределяем НДС «в т.ч.».
	if sumVAT.IsZero() && docTotals.TotalWithVAT.IsPositive() && docTotals.VATAmount.IsPositive() &&
		sumWith.Sub(docTotals.TotalWithVAT).Abs().LessThanOrEqual(tol) &&
		sumNo.Sub(sumWith).Abs().LessThanOrEqual(tol) {
		denomBase := docTotals.TotalWithVAT.Sub(docTotals.VATAmount)
		if denomBase.IsPositive() {
			inferredRate := docTotals.VATAmount.Mul(decimal.NewFromInt(100)).Div(denomBase).Round(0)
			rateLabel := fmt.Sprintf("%s%%", inferredRate.String())
			list := *items
			for i := range list {
				total := list[i].AmountWithVAT
				itemRate := inferredRate
				if r, isNoVAT, ok := parseVATRate(list[i].VATRate); ok {
					if isNoVAT {
						itemRate = decimal.Zero
					} else {
						itemRate = r
					}
				} else {
					list[i].VATRate = rateLabel
				}
				denom := decimal.NewFromInt(100).Add(itemRate)
				list[i].VATAmount = total.Mul(itemRate).Div(denom).Round(2)
				list[i].SetOrigin(FieldVATAmount, OriginComputed)
				list[i].AmountWithoutVAT = total.Sub(list[i].VATAmount)
				list[i].SetOrigin(FieldAmountWithoutVAT, OriginComputed)
			}
			*items = list
		}
	}
}

func parseItemsFromTable(tbl [][]string) ([]LineItem, Totals) {
	items, _, totals, _, _, _ := parseItemsFromTableWithInherited(tbl, newColMap(), false, 0)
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

func parseItemsFromTableWithInherited(tbl [][]string, inherited colMap, hasInherited bool, baseLineNo int) (items []LineItem, genSums []decimal.Decimal, totals Totals, isGrandTotal bool, usedMap colMap, ownHeader bool) {
	if len(tbl) == 0 {
		return nil, nil, Totals{}, false, newColMap(), false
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
	bestHeaderText := ""
	if headerRowIdx >= 0 && bestMap.score() >= 3 && bestMap.name >= 0 {
		ownHeader = true
		usedMap = bestMap
		if bestMap.vatRate >= 0 {
			bestHeaderText = strings.ToLower(strings.TrimSpace(cellAt(tbl[headerRowIdx], bestMap.vatRate)))
			if headerRowIdx > 0 {
				bestHeaderText = strings.ToLower(strings.TrimSpace(cellAt(tbl[headerRowIdx-1], bestMap.vatRate))) + " " + bestHeaderText
			}
		}
	} else if hasInherited && looksLikeContinuationTable(tbl, inherited) {
		bestMap = inherited
		usedMap = inherited
		startRow = 0
	} else {
		return nil, nil, Totals{}, false, newColMap(), false
	}

	// Если колонка названа просто «НДС» (без «ставка»/«%»), проверяем значения строк:
	// если в них денежные суммы (200.00 / >25 без '%'), это колонка СуммаНДС, а не СтавкаНДС.
	if ownHeader && bestMap.vatRate >= 0 && bestMap.vatAmt < 0 &&
		!strings.Contains(bestHeaderText, "ставка") && !strings.Contains(bestHeaderText, "%") {
		amtVotes, rateVotes := 0, 0
		for r := startRow; r < len(tbl); r++ {
			row := tbl[r]
			if isColumnNumberRow(row) || isSummaryRowText(strings.ToLower(strings.Join(row, " "))) {
				continue
			}
			cell := strings.TrimSpace(cellAt(row, bestMap.vatRate))
			if cell == "" || cell == "-" || cell == "—" {
				continue
			}
			lowCell := strings.ToLower(cell)
			if strings.Contains(cell, "%") || strings.Contains(lowCell, "без") {
				rateVotes++
				continue
			}
			if d, err := parseDecimalString(cell); err == nil {
				hasCents := strings.ContainsAny(cell, ".,")
				if d.GreaterThan(decimal.NewFromInt(25)) || (hasCents && d.IsPositive()) {
					amtVotes++
				} else if d.Equal(decimal.Zero) || d.Equal(decimal.NewFromInt(5)) || d.Equal(decimal.NewFromInt(7)) ||
					d.Equal(decimal.NewFromInt(10)) || d.Equal(decimal.NewFromInt(18)) ||
					d.Equal(decimal.NewFromInt(20)) || d.Equal(decimal.NewFromInt(22)) {
					rateVotes++
				} else if d.IsPositive() {
					amtVotes++
				}
			}
		}
		if amtVotes > 0 && amtVotes >= rateVotes {
			bestMap.vatAmt = bestMap.vatRate
			bestMap.vatRate = -1
			usedMap = bestMap
		}
	}

	for r := startRow; r < len(tbl); r++ {
		row := tbl[r]
		if isColumnNumberRow(row) {
			continue
		}
		joinedLow := strings.ToLower(strings.Join(row, " "))
		if isSummaryRowText(joinedLow) {
			rowGrand := !isPageSubtotalText(joinedLow)
			if rowGrand {
				if !isGrandTotal {
					totals = Totals{}
					isGrandTotal = true
				}
				totals.IsPageSubtotal = false
			}
			if rowGrand || !isGrandTotal {
				if !isGrandTotal {
					totals.IsPageSubtotal = true
				}
				extractTotalsFromRow(row, bestMap, &totals, rowGrand)
			}
			continue
		}

		name := cellAt(row, bestMap.name)
		if name == "" || len(name) < 2 {
			continue
		}

		qty, qtyOrigin := cellDecimalWithOrigin(row, bestMap.quantity)
		if bestMap.qtyIssued >= 0 {
			if qIss, qIssOrigin := cellDecimalWithOrigin(row, bestMap.qtyIssued); qIssOrigin == OriginParsed {
				qty, qtyOrigin = qIss, qIssOrigin
			} else if bestMap.qtyRequested >= 0 {
				if qReq, qReqOrigin := cellDecimalWithOrigin(row, bestMap.qtyRequested); qReqOrigin == OriginParsed {
					qty, qtyOrigin = qReq, qReqOrigin
				}
			}
		} else if qtyOrigin != OriginParsed && bestMap.qtyRequested >= 0 {
			qty, qtyOrigin = cellDecimalWithOrigin(row, bestMap.qtyRequested)
		}
		price, priceOrigin := cellMoneyPairWithOrigin(row, bestMap.price, bestMap.priceKop)
		vatRate := normalizeVATRate(cellAt(row, bestMap.vatRate))
		noVAT, noVATOrigin := cellDecimalWithOrigin(row, bestMap.noVAT)
		vatAmt, vatAmtOrigin := cellDecimalWithOrigin(row, bestMap.vatAmt)
		withVAT, withVATOrigin := cellDecimalWithOrigin(row, bestMap.withVAT)
		genSum, genSumOrigin := cellMoneyPairWithOrigin(row, bestMap.genericSum, bestMap.sumKop)

		// Если в таблице нет чисел вообще — это декоративная или текстовая строка.
		if qtyOrigin != OriginParsed && priceOrigin != OriginParsed &&
			noVATOrigin != OriginParsed && withVATOrigin != OriginParsed && genSumOrigin != OriginParsed {
			continue
		}

		// Если glm-ocr потерял последний заголовок <th> (например «Сумма с учетом НДС»),
		// а в строках данных за суммой НДС идёт лишняя числовая колонка — подхватываем её.
		if bestMap.withVAT < 0 && bestMap.noVAT >= 0 && bestMap.vatAmt >= 0 && len(row) > bestMap.vatAmt+1 {
			if extra, extraOrigin := cellDecimalWithOrigin(row, bestMap.vatAmt+1); extraOrigin == OriginParsed && extra.IsPositive() {
				withVAT = extra
				withVATOrigin = extraOrigin
			}
		}
		// Если в 15-колоночной таблице (ТОРГ-12 от glm-ocr) за «Без НДС» идут [ставка%, НДС, с НДС],
		// но из-за colspan в шапке колонки НДС/С НДС не сопоставились по заголовку — восстанавливаем по арифметике.
		if bestMap.noVAT >= 0 && noVAT.IsPositive() && len(row) > bestMap.noVAT+3 {
			rawRateCell := cellAt(row, bestMap.noVAT+1)
			lowRateCell := strings.ToLower(rawRateCell)
			if strings.Contains(rawRateCell, "%") || strings.Contains(lowRateCell, "без") {
				candVAT, candVATOrigin := cellDecimalWithOrigin(row, bestMap.noVAT+2)
				candWithVAT, candWithVATOrigin := cellDecimalWithOrigin(row, bestMap.noVAT+3)
				if candWithVAT.IsPositive() &&
					noVAT.Add(candVAT).Sub(candWithVAT).Abs().LessThanOrEqual(decimal.NewFromFloat(0.05)) {
					if vatRate == "" {
						vatRate = normalizeVATRate(rawRateCell)
					}
					if vatAmtOrigin != OriginParsed || vatAmt.IsZero() {
						vatAmt = candVAT
						vatAmtOrigin = candVATOrigin
					}
					if withVATOrigin != OriginParsed || withVAT.IsZero() {
						withVAT = candWithVAT
						withVATOrigin = candWithVATOrigin
					}
				}
			}
		}

		// Разруливаем общую колонку «Сумма», когда нет раздельных «Без НДС» и «С НДС».
		if genSumOrigin == OriginParsed && noVATOrigin != OriginParsed && withVATOrigin != OriginParsed {
			if vatAmt.IsZero() && (vatRate == "" || vatRate == "0%" || vatRate == "Без НДС") {
				noVAT = genSum
				noVATOrigin = OriginComputed
				withVAT = genSum
				withVATOrigin = OriginParsed
			} else if !vatAmt.IsZero() {
				if rate, isNoVAT, hasRate := parseVATRate(vatRate); hasRate && !isNoVAT && rate.GreaterThan(decimal.Zero) {
					// Проверяем, включает ли genSum НДС или нет.
					calcOnGen := genSum.Mul(rate).Div(decimal.NewFromInt(100)).Round(2)
					if calcOnGen.Sub(vatAmt).Abs().LessThanOrEqual(decimal.NewFromFloat(1.0)) {
						noVAT = genSum
						noVATOrigin = OriginParsed
						withVAT = genSum.Add(vatAmt)
						withVATOrigin = OriginComputed
					} else {
						withVAT = genSum
						withVATOrigin = OriginParsed
						noVAT = genSum.Sub(vatAmt)
						noVATOrigin = OriginComputed
					}
				} else if looksLikeVATOnTop(genSum, vatAmt) {
					noVAT = genSum
					noVATOrigin = OriginParsed
					withVAT = genSum.Add(vatAmt)
					withVATOrigin = OriginComputed
				} else {
					withVAT = genSum
					withVATOrigin = OriginParsed
					noVAT = genSum.Sub(vatAmt)
					noVATOrigin = OriginComputed
				}
			} else {
				withVAT = genSum
				withVATOrigin = OriginParsed
				if rate, isNoVAT, hasRate := parseVATRate(vatRate); hasRate && !isNoVAT && rate.GreaterThan(decimal.Zero) {
					denom := decimal.NewFromInt(100).Add(rate)
					vatAmt = withVAT.Mul(rate).Div(denom).Round(2)
					vatAmtOrigin = OriginComputed
					noVAT = withVAT.Sub(vatAmt)
					noVATOrigin = OriginComputed
				} else {
					noVAT = genSum
					noVATOrigin = OriginComputed
				}
			}
		}

		// Дозаполняем очевидные производные суммы, если одна из 3 колонок отсутствует.
		if withVATOrigin != OriginParsed && withVAT.IsZero() && !noVAT.IsZero() {
			withVAT = noVAT.Add(vatAmt)
			withVATOrigin = OriginComputed
		} else if noVATOrigin != OriginParsed && noVAT.IsZero() && !withVAT.IsZero() {
			noVAT = withVAT.Sub(vatAmt)
			noVATOrigin = OriginComputed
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
			FieldOrigins: map[string]ValueOrigin{
				FieldQuantity:         qtyOrigin,
				FieldPrice:            priceOrigin,
				FieldAmountWithoutVAT: noVATOrigin,
				FieldVATAmount:        vatAmtOrigin,
				FieldAmountWithVAT:    withVATOrigin,
			},
		})
		if bestMap.noVAT < 0 && bestMap.withVAT < 0 && genSum.IsPositive() {
			genSums = append(genSums, genSum)
		} else {
			genSums = append(genSums, decimal.Zero)
		}
	}

	return items, genSums, totals, isGrandTotal, usedMap, ownHeader
}

// looksLikeVATOnTop оценивает по стандартным ставкам НДС РФ (5, 7, 10, 18, 20, 22%),
// является ли genSum базой «без НДС» (vatAmt/genSum ≈ ставка) или суммой «в т.ч. НДС» (vatAmt/(genSum-vatAmt) ≈ ставка).
func looksLikeVATOnTop(genSum, vatAmt decimal.Decimal) bool {
	if !genSum.IsPositive() || !vatAmt.IsPositive() {
		return false
	}
	if genSum.LessThanOrEqual(vatAmt) {
		return true
	}
	hundred := decimal.NewFromInt(100)
	stdRates := []decimal.Decimal{
		decimal.NewFromInt(5),
		decimal.NewFromInt(7),
		decimal.NewFromInt(8),
		decimal.NewFromInt(10),
		decimal.NewFromInt(18),
		decimal.NewFromInt(20),
		decimal.NewFromInt(22),
	}
	nearestDist := func(pct decimal.Decimal) decimal.Decimal {
		best := decimal.NewFromInt(1000)
		for _, r := range stdRates {
			d := pct.Sub(r).Abs()
			if d.LessThan(best) {
				best = d
			}
		}
		return best
	}
	onTopPct := vatAmt.Mul(hundred).Div(genSum)
	inclPct := vatAmt.Mul(hundred).Div(genSum.Sub(vatAmt))
	distTop := nearestDist(onTopPct)
	distIncl := nearestDist(inclPct)
	return distTop.LessThanOrEqual(decimal.NewFromFloat(0.6)) && distTop.LessThan(distIncl)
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
		if cm.price >= 0 && cm.priceKop < 0 && i == cm.price+1 &&
			(low == "коп." || low == "коп" || (strings.Contains(low, "цена") && strings.Contains(low, "коп"))) {
			cm.priceKop = i
			continue
		}
		if cm.genericSum >= 0 && cm.sumKop < 0 && i == cm.genericSum+1 &&
			(low == "коп." || low == "коп" || (strings.Contains(low, "сумм") && strings.Contains(low, "коп"))) {
			cm.sumKop = i
			continue
		}
		if (strings.Contains(low, "отпущ") || strings.Contains(low, "затреб") || strings.Contains(low, "запрос")) &&
			(strings.Contains(low, "колич") || strings.Contains(low, "кол-во") || cm.quantity >= 0 || cm.qtyRequested >= 0 || cm.qtyIssued >= 0) {
			if strings.Contains(low, "отпущ") {
				if cm.qtyIssued < 0 {
					cm.qtyIssued = i
				}
				if cm.quantity < 0 {
					cm.quantity = i
				}
			} else {
				if cm.qtyRequested < 0 {
					cm.qtyRequested = i
				}
				if cm.quantity < 0 {
					cm.quantity = i
				}
			}
			continue
		}
		switch {
		case cm.lineNo < 0 && (low == "№" || low == "n" || low == "no" || low == "#" || low == "nr" || low == "nr." || strings.HasPrefix(low, "nr.") || strings.Contains(low, "п/п") || low == "№ п/п" || strings.Contains(low, "номер по пор") || strings.Contains(low, "no-мер")):
			cm.lineNo = i
		case cm.name < 0 && (strings.Contains(low, "наименование") || strings.Contains(low, "товары") || strings.Contains(low, "работы, услуги") || low == "товар" || low == "услуга" || low == "name" || low == "item" || strings.Contains(low, "description") || strings.Contains(low, "product") || strings.Contains(low, "denumir") || strings.Contains(low, "mărfur") || strings.Contains(low, "marfur")):
			cm.name = i
		case cm.article < 0 && (strings.Contains(low, "артикул") || low == "код" || strings.Contains(low, "код товара") || low == "sku" || low == "cod" || strings.Contains(low, "codul") || strings.Contains(low, "cod tarif")):
			cm.article = i
		case cm.unit < 0 && (strings.Contains(low, "ед.") || strings.Contains(low, "единиц") || low == "ед" || low == "еи" || strings.Contains(low, "изм") || low == "unit" || low == "uom" || low == "u.m" || low == "u.m." || low == "um" || strings.Contains(low, "unitate")):
			cm.unit = i
		case cm.quantity < 0 && (strings.Contains(low, "кол-во") || strings.Contains(low, "колич") || low == "кол." || low == "к-во" || low == "qty" || strings.Contains(low, "quantity") || strings.Contains(low, "cantit")) &&
			!strings.Contains(low, "одном месте") && !strings.Contains(low, "одной месте") && !strings.Contains(low, "мест, штук") && !strings.Contains(low, "упаковк"):
			cm.quantity = i
		case cm.price < 0 && (strings.Contains(low, "цена") || strings.Contains(low, "тариф") || low == "price" || strings.Contains(low, "unit price") || strings.Contains(low, "preț") || strings.Contains(low, "pret") || strings.Contains(low, "preţ")):
			cm.price = i
		case cm.noVAT < 0 && (strings.Contains(low, "без ндс") || strings.Contains(low, "без учета ндс") || strings.Contains(low, "без учёта ндс") || strings.Contains(low, "без налога") || strings.Contains(low, "fără tva") || strings.Contains(low, "fara tva")):
			cm.noVAT = i
		case cm.withVAT < 0 && (strings.Contains(low, "с ндс") || strings.Contains(low, "с учетом ндс") || strings.Contains(low, "с учётом ндс") || strings.Contains(low, "с налогом") || strings.Contains(low, "всего с") || strings.Contains(low, "cu tva") || strings.Contains(low, "valoare total") || strings.Contains(low, "suma total")):
			cm.withVAT = i
		case cm.vatRate < 0 && (strings.Contains(low, "ставка") || strings.Contains(low, "cota tva") || low == "ндс %" || low == "% ндс" || low == "ндс" || low == "tva" || low == "tva %" || low == "tva, %" || low == "vat" || strings.Contains(low, "vat rate") || strings.Contains(low, "tax rate")):
			cm.vatRate = i
		case cm.vatAmt < 0 && (strings.Contains(low, "сумма ндс") || strings.Contains(low, "сумма налога") || strings.Contains(low, "suma tva") || strings.Contains(low, "valoare tva") || (strings.Contains(low, "ндс, руб") && !strings.Contains(low, "без"))):
			cm.vatAmt = i
		case cm.genericSum < 0 && (strings.Contains(low, "сумма") || strings.Contains(low, "стоимость") || low == "всего" || low == "amount" || low == "total" || strings.Contains(low, "valoare") || low == "suma"):
			cm.genericSum = i
		}
	}
	// В ТОРГ-12 у glm-ocr колонка «сумма, руб. коп.» сразу после «НДС ставка,%» — это сумма НДС,
	// но только если таблица уже содержит колонку «без НДС» и колонка перед ней действительно «ставка/%»
	// (иначе «НДС | Сумма» или «Ставка НДС | Сумма» теряли бы общую колонку суммы строки).
	if cm.noVAT >= 0 && cm.vatRate >= 0 && cm.vatAmt < 0 && cm.genericSum == cm.vatRate+1 {
		rateHdr := strings.ToLower(strings.TrimSpace(row[cm.vatRate]))
		if strings.Contains(rateHdr, "ставка") || strings.Contains(rateHdr, "cota") || strings.Contains(rateHdr, "%") {
			cm.vatAmt = cm.genericSum
			cm.genericSum = -1
		}
	}
	return cm
}

func looksLikeDataRow(row []string) bool {
	if len(row) < 3 {
		return false
	}
	numCells := 0
	hasMoney := false
	for _, c := range row {
		if _, orig, err := parseDecimalWithOrigin(c); err == nil && orig == OriginParsed {
			numCells++
			if reMoney.MatchString(c) {
				hasMoney = true
			}
		}
	}
	return numCells >= 3 || (numCells >= 2 && hasMoney)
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

func hasWordToken(low, target string) bool {
	fields := strings.FieldsFunc(low, func(r rune) bool {
		return r == ' ' || r == '\t' || r == ':' || r == ';' || r == ',' || r == '.' || r == '(' || r == ')' || r == '/' || r == '-'
	})
	for _, f := range fields {
		if f == target {
			return true
		}
	}
	return false
}

func isPageSubtotalText(low string) bool {
	for _, kw := range []string{
		"по странице",
		"на странице",
		"по листу",
		"на листу",
		"промежуточный итог",
		"итог страницы",
		"итог листа",
		"total pe pagin",
		"subtotal",
		"перенос на",
		"итого перенос",
		"с перенос",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return hasWordToken(low, "перенос") && !strings.Contains(low, "переноск")
}

func isSummaryRowText(low string) bool {
	if isPageSubtotalText(low) {
		return true
	}
	for _, kw := range []string{
		"итого", "всего к оплате", "всего по накладной", "всего по документу",
		"всего по счету", "всего по счёту", "всего по упд", "всего по странице",
		"всего с ндс", "всего без ндс", "в том числе ндс", "в т.ч. ндс",
		"без налога (ндс)", "итого без ндс",
		"total spre plat", "total de plat", "total general", "total cu tva",
		"total fără tva", "total fara tva", "inclusiv tva", "suma tva",
	} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return hasWordToken(low, "total")
}

func extractTotalsFromRow(row []string, cm colMap, totals *Totals, overwrite bool) {
	low := strings.ToLower(strings.Join(row, " "))
	if v, orig := cellDecimalWithOrigin(row, cm.noVAT); orig == OriginParsed &&
		((!v.IsZero() && (overwrite || totals.AmountWithoutVAT.IsZero())) || (v.IsZero() && totals.Origin(FieldAmountWithoutVAT) != OriginParsed)) {
		totals.AmountWithoutVAT = v
		totals.SetOrigin(FieldAmountWithoutVAT, OriginParsed)
	}
	if v, orig := cellDecimalWithOrigin(row, cm.vatAmt); orig == OriginParsed &&
		((!v.IsZero() && (overwrite || totals.VATAmount.IsZero())) || (v.IsZero() && totals.Origin(FieldVATAmount) != OriginParsed)) {
		totals.VATAmount = v
		totals.SetOrigin(FieldVATAmount, OriginParsed)
	}
	if v, orig := cellDecimalWithOrigin(row, cm.withVAT); orig == OriginParsed &&
		((!v.IsZero() && (overwrite || totals.TotalWithVAT.IsZero())) || (v.IsZero() && totals.Origin(FieldTotalWithVAT) != OriginParsed)) {
		totals.TotalWithVAT = v
		totals.SetOrigin(FieldTotalWithVAT, OriginParsed)
	}
	if v, orig := cellMoneyPairWithOrigin(row, cm.genericSum, cm.sumKop); orig == OriginParsed &&
		cm.noVAT < 0 && cm.withVAT < 0 && !v.IsZero() && (overwrite || totals.TotalWithVAT.IsZero()) {
		totals.TotalWithVAT = v
		totals.SetOrigin(FieldTotalWithVAT, OriginParsed)
	}
	// Если итог написан в отдельной строке «В том числе НДС: 200.00», «Всего к оплате: 1200.00» или «Total spre plată: 1200.00».
	lastNum, lastOrig := lastDecimalInRowWithOrigin(row)
	if lastOrig != OriginParsed {
		return
	}
	switch {
	case (strings.Contains(low, "в том числе ндс") || strings.Contains(low, "в т.ч. ндс") ||
		strings.Contains(low, "сумма ндс") || strings.Contains(low, "inclusiv tva") ||
		strings.Contains(low, "suma tva") || strings.Contains(low, "total tva")) && !strings.Contains(low, "cu tva"):
		if (!lastNum.IsZero() && (overwrite || totals.VATAmount.IsZero())) || (lastNum.IsZero() && totals.Origin(FieldVATAmount) != OriginParsed) {
			totals.VATAmount = lastNum
			totals.SetOrigin(FieldVATAmount, OriginParsed)
		}
	case strings.Contains(low, "без ндс") || strings.Contains(low, "fără tva") || strings.Contains(low, "fara tva"):
		if (!lastNum.IsZero() && (overwrite || totals.AmountWithoutVAT.IsZero())) || (lastNum.IsZero() && totals.Origin(FieldAmountWithoutVAT) != OriginParsed) {
			totals.AmountWithoutVAT = lastNum
			totals.SetOrigin(FieldAmountWithoutVAT, OriginParsed)
		}
	case strings.Contains(low, "всего к оплате") || strings.Contains(low, "к оплате") || strings.Contains(low, "с ндс") ||
		strings.Contains(low, "итого") || strings.Contains(low, "total spre plat") || strings.Contains(low, "total de plat") ||
		strings.Contains(low, "cu tva") || strings.Contains(low, "total general") || hasWordToken(low, "total"):
		if !lastNum.IsZero() && (overwrite || totals.TotalWithVAT.IsZero()) {
			totals.TotalWithVAT = lastNum
			totals.SetOrigin(FieldTotalWithVAT, OriginParsed)
		} else if lastNum.IsZero() && (strings.Contains(low, "всего к оплате") || strings.Contains(low, "итого с ндс") || strings.Contains(low, "total spre plat")) && totals.Origin(FieldTotalWithVAT) != OriginParsed {
			totals.TotalWithVAT = lastNum
			totals.SetOrigin(FieldTotalWithVAT, OriginParsed)
		}
	}
}

func lastDecimalInRowWithOrigin(row []string) (decimal.Decimal, ValueOrigin) {
	hasZero := false
	for i := len(row) - 1; i >= 0; i-- {
		d, orig, err := parseDecimalWithOrigin(row[i])
		if err != nil || orig != OriginParsed {
			continue
		}
		if !d.IsZero() {
			return d, OriginParsed
		}
		hasZero = true
	}
	if hasZero {
		return decimal.Zero, OriginParsed
	}
	return decimal.Zero, OriginMissing
}

var (
	rePlainItemQtyUnit         = regexp.MustCompile(`^\s*(\d{1,4})[\.\)\s]+(.+?)\s+(\d+(?:[.,]\d+)?)\s+(шт\.?|усл\.?|кг|г|л|м|уп\.?|компл\.?|час|ед\.?|упак\.?)\s+(\d[\d\s'’]*(?:[.,]\d{2}|-\d{2}))\s+(\d[\d\s'’]*(?:[.,]\d{2}|-\d{2}))\s*$`)
	rePlainItemUnitQty         = regexp.MustCompile(`^\s*(\d{1,4})[\.\)\s]+(.+?)\s+(шт\.?|усл\.?|кг|г|л|м|уп\.?|компл\.?|час|ед\.?|упак\.?)\s+(\d+(?:[.,]\d+)?)\s+(\d[\d\s'’]*(?:[.,]\d{2}|-\d{2}))\s+(\d[\d\s'’]*(?:[.,]\d{2}|-\d{2}))\s*$`)
	rePlainInlineQtyUnitPrice  = regexp.MustCompile(`(?i)(.+?)\s+(\d+(?:[.,]\d+)?)\s+(шт\.?|усл\.?|кг|г|л|м|уп\.?|компл\.?|час|ед\.?|упак\.?)\s+(\d[\d\s'’]*(?:[.,]\d{2}|-\d{2}))\s+(\d[\d\s'’]*(?:[.,]\d{2}|-\d{2}))(?:\s+(.+))?\s*$`)
	reSparseRequisitionNumber  = regexp.MustCompile(`\b(\d[\d\s'’]*(?:[.,]\d{1,3})?)\b`)
	reTORG12Amounts            = regexp.MustCompile(`(?i)\s+(\d[\d\s'’]*[.,]\d{2})\s+(\d{1,2}(?:/\d{2,3})?%|без\s+(?:налога\s*\(?\s*)?ндс\)?)\s+(\d[\d\s'’]*[.,]\d{2}|[-—–]|0(?:[.,]0+)?)\s+(\d[\d\s'’]*[.,]\d{2})(?:\s|$)`)
	reTORG12UnitCode           = regexp.MustCompile(`(?i)(?:\s+([A-Za-zА-Яа-я0-9\-/]{1,16}))?\s+(шт\.?|пачка|уп\.?|упак\.?|коробка|компл\.?|кг|г|л|м|т|набор|рулон|лист)\s+(\d{3})\b`)
	reLineStartNum             = regexp.MustCompile(`^\s*(\d{1,4})(?:\s+(.*))?$`)
)

func parseItemsFromPlainLines(lines []string) []LineItem {
	if items := parseTORG12PlainLines(lines); len(items) > 0 {
		return items
	}
	var items []LineItem
	inTableRegion := false
	for _, line := range lines {
		low := strings.ToLower(strings.TrimSpace(line))
		if strings.Contains(low, "наименование") || strings.Contains(low, "товар") || strings.Contains(low, "артикул") {
			inTableRegion = true
		}
		var noStr, nameStr, unitStr, qtyStr, priceStr, sumStr string
		if m := rePlainItemQtyUnit.FindStringSubmatch(line); len(m) == 7 {
			noStr, nameStr, qtyStr, unitStr, priceStr, sumStr = m[1], m[2], m[3], m[4], m[5], m[6]
		} else if m := rePlainItemUnitQty.FindStringSubmatch(line); len(m) == 7 {
			noStr, nameStr, unitStr, qtyStr, priceStr, sumStr = m[1], m[2], m[3], m[4], m[5], m[6]
		} else if inTableRegion {
			if m := rePlainInlineQtyUnitPrice.FindStringSubmatch(line); len(m) == 7 {
				nameHead := strings.TrimSpace(m[1])
				qtyStr, unitStr, priceStr, sumStr = m[2], m[3], m[4], m[5]
				tail := strings.TrimSpace(m[6])
				if tail != "" && !strings.HasPrefix(strings.ToLower(tail), "итого") && !strings.HasPrefix(strings.ToLower(tail), "всего") {
					nameStr = strings.TrimSpace(nameHead + " " + tail)
				} else {
					nameStr = nameHead
				}
				noStr = fmt.Sprintf("%d", len(items)+1)
			} else {
				continue
			}
		} else {
			continue
		}
		no, _ := strconv.Atoi(noStr)
		qty, qtyOrigin, _ := parseDecimalWithOrigin(qtyStr)
		price, priceOrigin, _ := parseDecimalWithOrigin(priceStr)
		sum, sumOrigin, _ := parseDecimalWithOrigin(sumStr)
		if !qty.IsPositive() || !price.IsPositive() || !sum.IsPositive() {
			continue
		}
		items = append(items, LineItem{
			LineNo:        no,
			Name:          strings.TrimSpace(nameStr),
			Unit:          strings.TrimRight(strings.TrimSpace(unitStr), "."),
			Quantity:      qty,
			Price:         price,
			AmountWithVAT: sum,
			Confidence:    0.75,
			FieldOrigins: map[string]ValueOrigin{
				FieldQuantity:         qtyOrigin,
				FieldPrice:            priceOrigin,
				FieldAmountWithoutVAT: OriginMissing,
				FieldVATAmount:        OriginMissing,
				FieldAmountWithVAT:    sumOrigin,
			},
		})
	}
	return items
}

// extractSparseRequisitionItems восстанавливает товарную позицию из разреженной OCR-раскладки
// накладной-требования как в варианте «наименование до заголовков колонок», так и когда
// наименование и числа «кол-во / цена / сумма» следуют после шапки таблицы.
func extractSparseRequisitionItems(lines []string, totalWithVAT decimal.Decimal) []LineItem {
	nameStart := -1
	for i, line := range lines {
		low := strings.ToLower(strings.TrimSpace(line))
		if strings.Contains(low, "наименование") && (strings.Contains(low, "сорт") || strings.Contains(low, "размер") || strings.Contains(low, "товар")) {
			nameStart = i + 1
			break
		}
	}
	if nameStart < 0 || nameStart >= len(lines) {
		return nil
	}

	isHeaderOrUnitToken := func(low string) bool {
		switch low {
		case "раздел", "источник", "учреждение", "склад", "вид", "балансовая", "балансовная",
			"код", "статья", "статьи", "сталын", "операции", "стопыл",
			"количество", "запросовано", "затребовано", "отпущено", "получатель", "отправитель",
			"цена", "сумма", "ед.", "ед. изм.", "ед.изм.", "номенкл", "номенкл.", "номер", "№",
			"шт", "шт.", "штук", "кг", "л", "м", "уп", "уп.":
			return true
		}
		return false
	}

	var nameParts []string
	var cands []decimal.Decimal
	var unit string
	seenTotalHeader := false
	inFooter := false

	for i := nameStart; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if t == "" {
			continue
		}
		low := strings.ToLower(t)
		if strings.HasPrefix(low, "принял") || strings.HasPrefix(low, "сдал") || strings.HasPrefix(low, "утверждаю") {
			seenTotalHeader = true
			inFooter = true
			continue
		}
		if low == "шт" || low == "шт." || low == "кг" || low == "л" || low == "м" || low == "уп" || low == "уп." {
			if unit == "" {
				unit = strings.TrimRight(low, ".")
			}
			continue
		}
		if isHeaderOrUnitToken(low) {
			seenTotalHeader = true
			continue
		}
		if strings.HasPrefix(low, "итого") || strings.HasPrefix(low, "сумма:") {
			seenTotalHeader = true
			for _, tok := range extractMoneyStrings(t) {
				if d, orig, err := parseDecimalWithOrigin(tok); err == nil && orig == OriginParsed && d.IsPositive() {
					cands = append(cands, d)
				}
			}
			continue
		}
		// Чистая числовая/денежная строка (напр. "10", "137,97", "1 379,70", "167").
		strippedNum := strings.NewReplacer(" ", "", "\u00a0", "", ",", "", ".", "").Replace(t)
		isPureNumberLine := strippedNum != "" && strings.Trim(strippedNum, "0123456789") == ""
		if isPureNumberLine {
			seenTotalHeader = true
			for _, tok := range reSparseRequisitionNumber.FindAllString(t, -1) {
				if d, orig, err := parseDecimalWithOrigin(tok); err == nil && orig == OriginParsed && d.IsPositive() {
					cands = append(cands, d)
				}
			}
			continue
		}
		if inFooter {
			continue
		}
		// Пропускаем строчные числа внутри наименования вроде "50W AC85-265V 6000K", но собираем текст наименования.
		if !seenTotalHeader || strings.ContainsAny(t, "АБВГДЕЁЖЗИЙКЛМНОПРСТУФХЦЧШЩЪЫЬЭЮЯабвгдеёжзийклмнопрстуфхцчшщъыьэюяA-Za-z") {
			nameParts = append(nameParts, t)
		}
	}

	name := strings.TrimSpace(strings.Join(nameParts, " "))
	if name == "" {
		return nil
	}

	var bestQty, bestPrice, bestSum decimal.Decimal
	bestScore := -1
	tryCandidate := func(a, b, sum decimal.Decimal) {
		if !a.IsPositive() || !b.IsPositive() || !sum.IsPositive() {
			return
		}
		if a.Mul(b).Sub(sum).Abs().GreaterThan(decimal.NewFromFloat(0.5)) {
			return
		}
		qty, price := a, b
		if b.Equal(b.Truncate(0)) && !a.Equal(a.Truncate(0)) {
			qty, price = b, a
		}
		score := 0
		if totalWithVAT.IsPositive() && sum.Sub(totalWithVAT).Abs().LessThanOrEqual(decimal.NewFromFloat(0.5)) {
			score += 10
		}
		if !qty.Equal(decimal.NewFromInt(1)) {
			score += 3
		}
		if qty.Equal(qty.Truncate(0)) && !price.Equal(price.Truncate(0)) {
			score += 2
		}
		if score > bestScore || (score == bestScore && sum.GreaterThan(bestSum)) {
			bestScore = score
			bestQty, bestPrice, bestSum = qty, price, sum
		}
	}

	if totalWithVAT.IsPositive() {
		for i := 0; i < len(cands); i++ {
			for j := i + 1; j < len(cands); j++ {
				tryCandidate(cands[i], cands[j], totalWithVAT)
			}
		}
	}
	for k := 0; k < len(cands); k++ {
		for i := 0; i < len(cands); i++ {
			if i == k {
				continue
			}
			for j := i + 1; j < len(cands); j++ {
				if j == k {
					continue
				}
				tryCandidate(cands[i], cands[j], cands[k])
			}
		}
	}
	if bestScore < 0 {
		return nil
	}
	if unit == "" {
		unit = "шт"
	}
	return []LineItem{{
		LineNo:           1,
		Name:             name,
		Unit:             unit,
		Quantity:         bestQty,
		Price:            bestPrice,
		AmountWithoutVAT: bestSum,
		VATRate:          "Без НДС",
		AmountWithVAT:    bestSum,
		Confidence:       0.78,
		FieldOrigins: map[string]ValueOrigin{
			FieldQuantity:         OriginParsed,
			FieldPrice:            OriginParsed,
			FieldAmountWithoutVAT: OriginComputed,
			FieldVATAmount:        OriginMissing,
			FieldAmountWithVAT:    OriginParsed,
		},
	}}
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
		noVAT, noVATOrigin, _ := parseDecimalWithOrigin(row[m[2]:m[3]])
		vatRate := normalizeVATRate(row[m[4]:m[5]])
		vatAmt, vatAmtOrigin, _ := parseDecimalWithOrigin(row[m[6]:m[7]])
		withVAT, withVATOrigin, _ := parseDecimalWithOrigin(row[m[8]:m[9]])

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
			FieldOrigins: map[string]ValueOrigin{
				FieldQuantity:         OriginParsed,
				FieldPrice:            OriginParsed,
				FieldAmountWithoutVAT: noVATOrigin,
				FieldVATAmount:        vatAmtOrigin,
				FieldAmountWithVAT:    withVATOrigin,
			},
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
	d, _ := cellDecimalWithOrigin(row, idx)
	return d
}

func cellDecimalWithOrigin(row []string, idx int) (decimal.Decimal, ValueOrigin) {
	s := cellAt(row, idx)
	if s == "" {
		return decimal.Zero, OriginMissing
	}
	d, origin, err := parseDecimalWithOrigin(s)
	if err != nil {
		return decimal.Zero, OriginMissing
	}
	return d, origin
}

// cellMoneyPairWithOrigin объединяет основную ячейку (Руб.) и опциональную ячейку копеек (Коп.),
// используемую в раздельных графах «Цена Руб.|Коп.» и «Сумма Руб.|Коп.».
func cellMoneyPairWithOrigin(row []string, mainIdx, kopIdx int) (decimal.Decimal, ValueOrigin) {
	mainVal, orig := cellDecimalWithOrigin(row, mainIdx)
	if kopIdx < 0 || orig != OriginParsed {
		return mainVal, orig
	}
	mainRaw := cellAt(row, mainIdx)
	if strings.ContainsAny(mainRaw, ".,-") {
		return mainVal, orig
	}
	kopRaw := digitsOnly(cellAt(row, kopIdx))
	if kopRaw == "" {
		return mainVal, orig
	}
	kopInt, err := strconv.Atoi(kopRaw)
	if err != nil || kopInt < 0 || kopInt >= 100 {
		return mainVal, orig
	}
	return mainVal.Add(decimal.NewFromInt(int64(kopInt)).Div(decimal.NewFromInt(100))), OriginParsed
}

// ── 5. Итоги документа ─────────────────────────────────────────────────────

var reMoney = regexp.MustCompile(`(\d{1,3}(?:[\s\x{00A0}'’]\d{3})*[.,]\d{2}|\d+[.,]\d{2}|\d+-\d{2})`)

func extractMoneyStrings(line string) []string {
	var out []string
	for _, loc := range reMoney.FindAllStringIndex(line, -1) {
		tok := line[loc[0]:loc[1]]
		if strings.Contains(tok, "-") {
			if loc[0] > 0 {
				prev := []rune(line[:loc[0]])
				lastPrev := prev[len(prev)-1]
				if lastPrev == '-' || lastPrev == '.' || lastPrev == '/' || (lastPrev >= '0' && lastPrev <= '9') || (lastPrev >= 'A' && lastPrev <= 'Z') || (lastPrev >= 'a' && lastPrev <= 'z') {
					continue
				}
			}
			if loc[1] < len(line) {
				next := []rune(line[loc[1]:])[0]
				if next == '-' || next == '.' || next == '/' || (next >= '0' && next <= '9') {
					continue
				}
			}
		}
		out = append(out, tok)
	}
	return out
}

func ensureTotalsOrigins(t *Totals) {
	if t == nil {
		return
	}
	for _, field := range []string{FieldAmountWithoutVAT, FieldVATAmount, FieldTotalWithVAT} {
		if t.Origin(field) == "" {
			t.SetOrigin(field, OriginMissing)
		}
	}
}

func extractAlgoTotals(lines []string, _ [][][]string, tableTotals Totals, items []LineItem) Totals {
	t := tableTotals
	if tableTotals.FieldOrigins != nil {
		t.FieldOrigins = make(map[string]ValueOrigin, len(tableTotals.FieldOrigins))
		for k, v := range tableTotals.FieldOrigins {
			t.FieldOrigins[k] = v
		}
	}

	promotedFromSubtotal := false
	promoteGrandTotal := func() {
		if t.IsPageSubtotal && !promotedFromSubtotal {
			t = Totals{IsPageSubtotal: false}
			promotedFromSubtotal = true
		}
	}

	for i, line := range lines {
		low := strings.ToLower(line)
		lineIsSubtotal := isPageSubtotalText(low)
		// Если уже есть подтверждённый общий итог документа, промежуточные итоги страницы игнорируем.
		if lineIsSubtotal && !t.IsPageSubtotal && (t.Origin(FieldTotalWithVAT) == OriginParsed || t.Origin(FieldAmountWithoutVAT) == OriginParsed || !t.TotalWithVAT.IsZero()) {
			continue
		}

		nums := extractMoneyStrings(line)
		if len(nums) == 0 && (strings.HasPrefix(low, "итого") || strings.HasPrefix(low, "всего по накладной") || strings.HasPrefix(low, "всего по документу") || strings.HasPrefix(low, "всего по листу") || strings.HasPrefix(low, "total")) && i+1 < len(lines) {
			nextNums := extractMoneyStrings(lines[i+1])
			if len(nextNums) >= 3 {
				nums = nextNums
			}
		}
		if len(nums) == 0 {
			continue
		}
		lastVal, lastOrig, err := parseDecimalWithOrigin(nums[len(nums)-1])
		if err != nil || lastOrig != OriginParsed {
			continue
		}
		if (strings.HasPrefix(low, "итого") || strings.HasPrefix(low, "всего по накладной") || strings.HasPrefix(low, "всего по документу") || strings.HasPrefix(low, "всего по листу") || strings.HasPrefix(low, "total") || lineIsSubtotal) && len(nums) >= 3 {
			a, errA := parseDecimalString(nums[len(nums)-3])
			b, errB := parseDecimalString(nums[len(nums)-2])
			c, errC := parseDecimalString(nums[len(nums)-1])
			if errA == nil && errB == nil && errC == nil && a.Add(b).Sub(c).Abs().LessThanOrEqual(decimal.NewFromFloat(0.02)) {
				if !lineIsSubtotal {
					promoteGrandTotal()
				}
				if t.Origin(FieldAmountWithoutVAT) != OriginParsed && t.AmountWithoutVAT.IsZero() {
					t.AmountWithoutVAT = a
					t.SetOrigin(FieldAmountWithoutVAT, OriginParsed)
				}
				if t.Origin(FieldVATAmount) != OriginParsed && t.VATAmount.IsZero() {
					t.VATAmount = b
					t.SetOrigin(FieldVATAmount, OriginParsed)
				}
				if t.Origin(FieldTotalWithVAT) != OriginParsed && t.TotalWithVAT.IsZero() {
					t.TotalWithVAT = c
					t.SetOrigin(FieldTotalWithVAT, OriginParsed)
				}
				if lineIsSubtotal && !promotedFromSubtotal {
					t.IsPageSubtotal = true
				}
				continue
			}
		}
		switch {
		case (strings.Contains(low, "в том числе ндс") || strings.Contains(low, "в т.ч. ндс") || strings.Contains(low, "итого ндс") ||
			strings.Contains(low, "inclusiv tva") || strings.Contains(low, "suma tva") || strings.Contains(low, "total tva")) && !strings.Contains(low, "cu tva"):
			if !lineIsSubtotal {
				promoteGrandTotal()
			}
			if t.Origin(FieldVATAmount) != OriginParsed && t.VATAmount.IsZero() {
				t.VATAmount = lastVal
				t.SetOrigin(FieldVATAmount, OriginParsed)
			}
		case strings.Contains(low, "итого без ндс") || strings.Contains(low, "всего без ндс") ||
			strings.Contains(low, "total fără tva") || strings.Contains(low, "total fara tva"):
			if !lineIsSubtotal {
				promoteGrandTotal()
			}
			if t.Origin(FieldAmountWithoutVAT) != OriginParsed && t.AmountWithoutVAT.IsZero() {
				t.AmountWithoutVAT = lastVal
				t.SetOrigin(FieldAmountWithoutVAT, OriginParsed)
			}
		case strings.Contains(low, "всего к оплате") || strings.Contains(low, "итого к оплате") || strings.Contains(low, "всего по документу") || strings.Contains(low, "итого по документу") || strings.Contains(low, "всего по накладной") || strings.Contains(low, "итого по накладной") || strings.Contains(low, "итого с ндс") || strings.Contains(low, "всего с ндс") || strings.HasPrefix(low, "итого:") || strings.HasPrefix(low, "итого ") || strings.Contains(low, "total spre plat") || strings.Contains(low, "total de plat") || strings.Contains(low, "total cu tva") || strings.Contains(low, "total general") || strings.HasPrefix(low, "total:") || strings.HasPrefix(low, "total ") || lineIsSubtotal:
			if !lineIsSubtotal {
				promoteGrandTotal()
			}
			if !lastVal.IsZero() && t.Origin(FieldTotalWithVAT) != OriginParsed && t.TotalWithVAT.IsZero() {
				t.TotalWithVAT = lastVal
				t.SetOrigin(FieldTotalWithVAT, OriginParsed)
				if lineIsSubtotal && !promotedFromSubtotal {
					t.IsPageSubtotal = true
				}
			} else if lastVal.IsZero() && !lineIsSubtotal && (strings.Contains(low, "всего к оплате") || strings.Contains(low, "итого с ндс") || strings.Contains(low, "total spre plat") || strings.HasPrefix(low, "итого:")) && t.Origin(FieldTotalWithVAT) != OriginParsed {
				t.TotalWithVAT = lastVal
				t.SetOrigin(FieldTotalWithVAT, OriginParsed)
			}
		}
	}

	// Если итоги не найдены в тексте (или найдены только промежуточные итоги одной из страниц,
	// не совпадающие со сводной суммой всех позиций документа), вычисляем из распознанных строк таблицы.
	if len(items) > 0 {
		var sumNoVAT, sumVAT, sumWithVAT decimal.Decimal
		var hasNoVAT, hasVAT, hasWithVAT bool
		allHaveLineAmount := true
		for _, it := range items {
			sumNoVAT = sumNoVAT.Add(it.AmountWithoutVAT)
			sumVAT = sumVAT.Add(it.VATAmount)
			sumWithVAT = sumWithVAT.Add(it.AmountWithVAT)
			if it.Origin(FieldAmountWithoutVAT) != OriginMissing {
				hasNoVAT = true
			}
			if it.Origin(FieldVATAmount) != OriginMissing {
				hasVAT = true
			}
			if it.Origin(FieldAmountWithVAT) != OriginMissing {
				hasWithVAT = true
			}
			if it.Origin(FieldAmountWithVAT) == OriginMissing && it.Origin(FieldAmountWithoutVAT) == OriginMissing {
				allHaveLineAmount = false
			}
		}
		if t.IsPageSubtotal && allHaveLineAmount && hasWithVAT && !sumWithVAT.IsZero() &&
			t.TotalWithVAT.Sub(sumWithVAT).Abs().GreaterThan(decimal.NewFromFloat(0.02)) {
			t = Totals{
				AmountWithoutVAT: sumNoVAT,
				VATAmount:        sumVAT,
				TotalWithVAT:     sumWithVAT,
				IsPageSubtotal:   false,
				FieldOrigins: map[string]ValueOrigin{
					FieldAmountWithoutVAT: OriginComputed,
					FieldVATAmount:        OriginComputed,
					FieldTotalWithVAT:     OriginComputed,
				},
			}
			ensureTotalsOrigins(&t)
			return t
		}
		if t.Origin(FieldTotalWithVAT) != OriginParsed && t.TotalWithVAT.IsZero() {
			if allHaveLineAmount && hasWithVAT && !sumWithVAT.IsZero() {
				t.TotalWithVAT = sumWithVAT
				t.SetOrigin(FieldTotalWithVAT, OriginComputed)
			} else if t.Origin(FieldAmountWithoutVAT) == OriginParsed && (t.Origin(FieldVATAmount) == OriginParsed || !t.VATAmount.IsZero()) {
				t.TotalWithVAT = t.AmountWithoutVAT.Add(t.VATAmount)
				t.SetOrigin(FieldTotalWithVAT, OriginComputed)
			}
		}
		if t.Origin(FieldVATAmount) != OriginParsed && t.VATAmount.IsZero() {
			if hasVAT && !sumVAT.IsZero() {
				t.VATAmount = sumVAT
				t.SetOrigin(FieldVATAmount, OriginComputed)
			} else if t.Origin(FieldTotalWithVAT) == OriginParsed && t.Origin(FieldAmountWithoutVAT) == OriginParsed && t.TotalWithVAT.GreaterThanOrEqual(t.AmountWithoutVAT) {
				t.VATAmount = t.TotalWithVAT.Sub(t.AmountWithoutVAT)
				t.SetOrigin(FieldVATAmount, OriginComputed)
			}
		}
		if t.Origin(FieldAmountWithoutVAT) != OriginParsed && t.AmountWithoutVAT.IsZero() {
			if (t.Origin(FieldTotalWithVAT) == OriginParsed || t.Origin(FieldTotalWithVAT) == OriginComputed) && !t.TotalWithVAT.IsZero() {
				t.AmountWithoutVAT = t.TotalWithVAT.Sub(t.VATAmount)
				t.SetOrigin(FieldAmountWithoutVAT, OriginComputed)
			} else if hasNoVAT && !sumNoVAT.IsZero() {
				t.AmountWithoutVAT = sumNoVAT
				t.SetOrigin(FieldAmountWithoutVAT, OriginComputed)
			}
		}
	} else {
		if t.Origin(FieldTotalWithVAT) != OriginParsed && t.TotalWithVAT.IsZero() && t.Origin(FieldAmountWithoutVAT) == OriginParsed && (t.Origin(FieldVATAmount) == OriginParsed || !t.VATAmount.IsZero()) {
			t.TotalWithVAT = t.AmountWithoutVAT.Add(t.VATAmount)
			t.SetOrigin(FieldTotalWithVAT, OriginComputed)
		}
		if t.Origin(FieldAmountWithoutVAT) != OriginParsed && t.AmountWithoutVAT.IsZero() && !t.TotalWithVAT.IsZero() {
			t.AmountWithoutVAT = t.TotalWithVAT.Sub(t.VATAmount)
			t.SetOrigin(FieldAmountWithoutVAT, OriginComputed)
		}
	}

	ensureTotalsOrigins(&t)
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
