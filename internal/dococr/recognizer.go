package dococr

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/ivantit66/onebase/internal/llm"
	"github.com/ivantit66/onebase/internal/pdfimport"
)

// MaxFileSize — максимальный размер входного файла для распознавания (25 МБ).
const MaxFileSize = 25 << 20

// Режимы скорости/качества локального OCR-распознавания.
const (
	OCRQualityFast   = "fast"
	OCRQualityMedium = "medium"
	OCRQualitySlow   = "slow"
)

func normalizeOCRQuality(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case OCRQualityFast:
		return OCRQualityFast
	case OCRQualitySlow:
		return OCRQualitySlow
	default:
		return OCRQualityMedium
	}
}

// LLMClient — минимальный интерфейс запуска LLM (удовлетворяется *llm.Runner).
type LLMClient interface {
	Run(ctx context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error)
}

// Options настраивает поведение Recognizer.
type Options struct {
	Task            string // профиль задачи LLM для Vision/OCR (по умолчанию llm.TaskDocuments)
	TextTask        string // профиль для векторных PDF и 2-го этапа JSON-разбора (по умолчанию Task, либо llm.TaskAnalysis при TwoStageOCR)
	TwoStageOCR     bool   // двухэтапный конвейер: специализированная OCR-модель (документы) → текст в JSON (анализ)
	AlgoParse       bool   // алгоритмический разбор текста в JSON/Excel без второй нейросети
	VerifyWithOCR   bool   // выполнять повторную OCR-перепроверку при ошибках сверки или неподтверждённых полях
	OCRQuality      string // режим локального OCR: "fast" | "medium" | "slow" (по умолчанию "medium")
	OCRPrompt       string // короткий промпт для OCR-модели на 1-м этапе (по умолчанию "Text Recognition:")
	ForceVision     bool   // принудительно отправлять PDF в Vision даже при наличии текстового слоя
	HybridPDFVision bool   // для векторных PDF передавать и текстовый слой, и сам PDF в Vision
	MaxPDFPages     int    // лимит страниц при растеризации PDF (0 = все страницы батчами)
	Temperature     float64
	MaxTokens       int
}

// BatchOptions задаёт параметры пакетной обработки.
type BatchOptions struct {
	Concurrency int // число параллельных воркеров (по умолчанию 2)
}

// Recognizer выполняет распознавание первичных бухгалтерских документов.
type Recognizer struct {
	client LLMClient
	opts   Options
}

// NewRecognizer создаёт Recognizer поверх LLMClient (например *llm.Runner).
func NewRecognizer(client LLMClient, opts Options) *Recognizer {
	if opts.Task == "" {
		opts.Task = llm.TaskDocuments
	}
	if opts.MaxTokens <= 0 {
		opts.MaxTokens = llm.DefaultDocMaxTokens
	}
	return &Recognizer{client: client, opts: opts}
}

// IsSupportedFile возвращает true для форматов документов, изображений и таблиц
// при автоматическом сканировании каталогов. Одиночные файлы и загрузки через UI
// поддерживают также любые текстовые, структурированные и нестандартные форматы.
func IsSupportedFile(path string) bool {
	if detectImageOrPDFMIME(path, nil) != "" {
		return true
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".xlsx", ".xlsm", ".xltx", ".xltm", ".docx", ".odt", ".rtf":
		return true
	}
	return false
}

func mimeByExt(path string) string {
	return detectImageOrPDFMIME(path, nil)
}

// CollectFiles собирает список поддерживаемых файлов из пути (одиночный файл или папка).
func CollectFiles(target string, recursive bool) ([]string, error) {
	info, err := os.Stat(target)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return []string{target}, nil
	}

	var files []string
	if recursive {
		err = filepath.WalkDir(target, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !d.IsDir() && IsSupportedFile(p) {
				files = append(files, p)
			}
			return nil
		})
	} else {
		entries, readErr := os.ReadDir(target)
		if readErr != nil {
			return nil, readErr
		}
		for _, e := range entries {
			if !e.IsDir() {
				p := filepath.Join(target, e.Name())
				if IsSupportedFile(p) {
					files = append(files, p)
				}
			}
		}
	}
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	if len(files) == 0 {
		return nil, fmt.Errorf("dococr: в каталоге %q не найдено файлов PNG/JPEG/WEBP/PDF", target)
	}
	return files, nil
}

// RecognizeFile читает файл с диска и распознаёт документ.
func (r *Recognizer) RecognizeFile(ctx context.Context, path string) (*Document, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("dococr: %w", err)
	}
	if info.Size() > MaxFileSize {
		return nil, fmt.Errorf("dococr: файл %q превышает лимит %d МБ", path, MaxFileSize>>20)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("dococr: не удалось прочитать %q: %w", path, err)
	}
	return r.RecognizeBytes(ctx, filepath.Base(path), data)
}

// RecognizeBytes распознаёт документ из байтов в памяти.
func (r *Recognizer) RecognizeBytes(ctx context.Context, filename string, data []byte) (*Document, error) {
	if r == nil || (r.client == nil && !r.opts.AlgoParse) {
		return nil, fmt.Errorf("dococr: клиент LLM не инициализирован")
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("dococr: пустой файл %q", filename)
	}
	if len(data) > MaxFileSize {
		return nil, fmt.Errorf("dococr: файл %q превышает лимит %d МБ", filename, MaxFileSize>>20)
	}

	mime := detectImageOrPDFMIME(filename, data)

	task := r.opts.Task
	textTask := r.opts.TextTask
	if textTask == "" {
		if r.opts.TwoStageOCR {
			textTask = llm.TaskAnalysis
		} else {
			textTask = task
		}
	}

	mode := ModeVision
	pageCount := 1
	var parts []llm.Part
	useVectorText := false
	var sourceText string
	var textPages []string
	var visionPages [][]byte
	visionMIME := mime
	pdfTruncated := false
	pdfTotalPages := 0
	var totalInTokens, totalOutTokens int
	var anyLLMTruncated bool

	ocrQuality := normalizeOCRQuality(r.opts.OCRQuality)
	pdfRenderWidth := defaultPDFRenderWidth
	if ocrQuality == OCRQualitySlow {
		pdfRenderWidth = slowPDFRenderWidth
	}
	switch {
	case mime == "":
		pages, ok, exErr := extractDocumentPages(filename, data)
		if exErr != nil {
			return nil, fmt.Errorf("dococr: не удалось прочитать %q: %w", filename, exErr)
		}
		if !ok || len(pages) == 0 {
			return nil, fmt.Errorf("dococr: неподдерживаемый или пустой бинарный файл %q", filename)
		}
		useVectorText = true
		mode = ModeDocumentText
		task = textTask
		pageCount = len(pages)
		textPages = pages
		sourceText = strings.Join(pages, "\n")
		parts = []llm.Part{
			llm.TextPart(buildTextPrompt(filename, pages)),
		}
	case mime == "application/pdf":
		var txt pdfimport.ExtractedText
		var textErr error
		if !r.opts.ForceVision {
			txt, textErr = pdfimport.ExtractTextBytes(data)
		}
		if txt.PageCount > 0 {
			pageCount = txt.PageCount
		}

		if !r.opts.ForceVision && textErr == nil && txt.HasText && hasMeaningfulText(txt.Pages) {
			useVectorText = true
			textPages = txt.Pages
			sourceText = strings.Join(txt.Pages, "\n")
			if r.opts.HybridPDFVision {
				mode = ModePDFTextVision
				b64 := base64.StdEncoding.EncodeToString(data)
				parts = []llm.Part{
					llm.TextPart(buildVisionPrompt(filename, txt.Pages)),
					llm.ImagePart(b64, mime),
				}
			} else {
				mode = ModePDFText
				task = textTask
				parts = []llm.Part{
					llm.TextPart(buildTextPrompt(filename, txt.Pages)),
				}
			}
		} else {
			// Скан (ErrNoTextLayer) или принудительный Vision для PDF.
			mode = ModeVision
			if errors.Is(textErr, pdfimport.ErrNoTextLayer) && txt.PageCount > 0 {
				pageCount = txt.PageCount
			}
			// Для локальных OCR-пайплайнов (AlgoParse / TwoStageOCR) сразу растеризуем
			// страницы PDF в PNG, так как LM Studio / Ollama не принимают raw PDF.
			if r.opts.AlgoParse || r.opts.TwoStageOCR {
				if rend, rErr := renderPDFPagesToPNGWithWidth(ctx, data, r.opts.MaxPDFPages, pdfRenderWidth); rErr == nil && len(rend.Pages) > 0 {
					visionPages = rend.Pages
					visionMIME = "image/png"
					pageCount = len(rend.Pages)
					pdfTruncated = rend.Truncated
					pdfTotalPages = rend.TotalPages
				}
			}
			if len(visionPages) == 0 {
				visionPages = [][]byte{data}
				visionMIME = mime
				parts = []llm.Part{
					llm.TextPart(buildVisionPrompt(filename, nil)),
					llm.ImagePart(base64.StdEncoding.EncodeToString(data), mime),
				}
			} else {
				parts = buildVisionImageParts(buildVisionPrompt(filename, nil), visionPages, visionMIME)
			}
		}
	default:
		switch ocrQuality {
		case OCRQualityFast:
			mime, data = normalizeVisionImageWithLimits(mime, data, 1000, 1400)
		case OCRQualitySlow:
			mime, data = normalizeVisionImageWithLimits(mime, data, 1600, 2400)
		default:
			mime, data = normalizeVisionImage(mime, data)
		}
		visionPages = [][]byte{data}
		visionMIME = mime
		b64 := base64.StdEncoding.EncodeToString(data)
		parts = []llm.Part{
			llm.TextPart(buildVisionPrompt(filename, nil)),
			llm.ImagePart(b64, mime),
		}
	}

	appendPipelineWarnings := func(doc *Document) {
		if doc == nil {
			return
		}
		if pdfTruncated {
			doc.Warnings = append(doc.Warnings, Warning{
				Severity: SeverityWarn,
				Code:     "PDF_PAGES_TRUNCATED",
				Field:    "quality.page_count",
				Message:  fmt.Sprintf("Распознаны первые %d из %d страниц PDF (достигнут настроенный лимит страниц)", len(visionPages), pdfTotalPages),
			})
		}
		if anyLLMTruncated {
			doc.Warnings = append(doc.Warnings, Warning{
				Severity: SeverityWarn,
				Code:     "LLM_OUTPUT_TRUNCATED",
				Field:    "items",
				Message:  "Ответ языковой модели был оборван по лимиту выходных токенов — проверьте полноту последних строк документа",
			})
		}
		if pdfTruncated || anyLLMTruncated {
			doc.ValidationStatus = computeStatus(doc.Warnings)
		}
	}

	if r.opts.AlgoParse {
		if useVectorText {
			doc := ParseDocumentText(filename, sourceText)
			doc.Quality.SourceFile = filename
			doc.Quality.PageCount = pageCount
			doc.Quality.Mode = ModeAlgo
			doc.Quality.Model = "algorithm"
			doc.Quality.RawNotes = truncateRunes(sourceText, 8000)
			VerifyAgainstText(doc, sourceText)
			appendPipelineWarnings(doc)
			return doc, nil
		}
		if r.client == nil {
			return nil, fmt.Errorf("dococr: для распознавания изображения %q требуется OCR-модель", filename)
		}
		ocrPrompt := strings.TrimSpace(r.opts.OCRPrompt)
		if ocrPrompt == "" {
			ocrPrompt = "Text Recognition:"
		}
		ocrTemp := r.opts.Temperature
		if ocrTemp <= 0 {
			ocrTemp = 0.01
		}
		ocrMaxTok := r.opts.MaxTokens
		if ocrQuality == OCRQualityFast && (ocrMaxTok <= 0 || ocrMaxTok > 4096) {
			ocrMaxTok = 4096
		}

		var pageTexts []string
		var modelUsed string
		for _, pageImg := range visionPages {
			b64 := base64.StdEncoding.EncodeToString(pageImg)
			ocrReq := llm.ChatRequest{
				Messages: []llm.Message{{
					Role: llm.RoleUser,
					Parts: []llm.Part{
						llm.TextPart(ocrPrompt),
						llm.ImagePart(b64, visionMIME),
					},
				}},
				Temperature: ocrTemp,
				MaxTokens:   ocrMaxTok,
				JSON:        false,
			}
			ocrResp, inTok, outTok, ocrErr := r.runWithTruncationRetry(ctx, r.opts.Task, ocrReq)
			totalInTokens += inTok
			totalOutTokens += outTok
			if ocrErr != nil {
				return nil, fmt.Errorf("dococr: ошибка OCR-этапа %q: %w", filename, ocrErr)
			}
			if ocrResp.Truncated {
				anyLLMTruncated = true
			}
			if modelUsed == "" && ocrResp.Model != "" {
				modelUsed = ocrResp.Model
			}
			if strings.TrimSpace(ocrResp.Text) != "" {
				pageTexts = append(pageTexts, ocrResp.Text)
			}
		}
		rawCombined := strings.Join(pageTexts, "\n\n")
		if strings.TrimSpace(rawCombined) == "" {
			return nil, fmt.Errorf("dococr: OCR-модель вернула пустой текст для %q", filename)
		}
		doc := ParseDocumentText(filename, rawCombined)

		// В среднем режиме запускаем "Table Recognition:" только если таблица не нашлась;
		// в долгом — всегда снимаем отдельную HTML-таблицу и берём более полный результат;
		// в быстром — ограничиваемся одним проходом.
		runTablePass := ocrPrompt == "Text Recognition:" && doc.Header.DocType != DocTypePaymentOrder &&
			((ocrQuality == OCRQualityMedium && len(doc.Items) == 0) || ocrQuality == OCRQualitySlow)
		if runTablePass {
			var tableTexts []string
			for _, pageImg := range visionPages {
				b64 := base64.StdEncoding.EncodeToString(pageImg)
				tableReq := llm.ChatRequest{
					Messages: []llm.Message{{
						Role: llm.RoleUser,
						Parts: []llm.Part{
							llm.TextPart("Table Recognition:"),
							llm.ImagePart(b64, visionMIME),
						},
					}},
					Temperature: ocrTemp,
					MaxTokens:   ocrMaxTok,
					JSON:        false,
				}
				if tableResp, inTok, outTok, tErr := r.runWithTruncationRetry(ctx, r.opts.Task, tableReq); tErr == nil {
					totalInTokens += inTok
					totalOutTokens += outTok
					if tableResp.Truncated {
						anyLLMTruncated = true
					}
					if strings.TrimSpace(tableResp.Text) != "" {
						tableTexts = append(tableTexts, tableResp.Text)
					}
				}
			}
			if len(tableTexts) > 0 {
				tableCombined := strings.Join(tableTexts, "\n\n")
				tableDoc := ParseDocumentText(filename, tableCombined)
				if ocrItemsRichness(tableDoc.Items) > ocrItemsRichness(doc.Items) {
					doc.Items = tableDoc.Items
					if doc.Header.Totals.TotalWithVAT.IsZero() && !tableDoc.Header.Totals.TotalWithVAT.IsZero() {
						doc.Header.Totals = tableDoc.Header.Totals
					}
					rawCombined = rawCombined + "\n\n--- Table Recognition ---\n" + tableCombined
				}
			}
		}

		// Добор потерянных реквизитов шапки по кропу: в быстром режиме отключён;
		// в среднем — по средней полосе при потере номера/даты/имени;
		// в долгом — также по верхней полосе при потере ИНН/КПП/сторон.
		headerImproved := false
		if ocrQuality != OCRQualityFast && r.opts.VerifyWithOCR && len(visionPages) > 0 && visionMIME != "application/pdf" {
			cropMaxTok := r.opts.MaxTokens
			if cropMaxTok <= 0 || cropMaxTok > 1024 {
				cropMaxTok = 1024
			}
			cropDim := 1200
			if ocrQuality == OCRQualitySlow {
				cropDim = 1800
			}
			runCropBand := func(yStart, yEnd float64, label string) {
				cropImg, ok := cropImageBandPNG(visionPages[0], yStart, yEnd, cropDim)
				if !ok {
					return
				}
				cropReq := llm.ChatRequest{
					Messages: []llm.Message{{
						Role: llm.RoleUser,
						Parts: []llm.Part{
							llm.TextPart(ocrPrompt),
							llm.ImagePart(base64.StdEncoding.EncodeToString(cropImg), "image/png"),
						},
					}},
					Temperature: ocrTemp,
					MaxTokens:   cropMaxTok,
					JSON:        false,
				}
				if cropResp, cErr := r.client.Run(ctx, r.opts.Task, cropReq); cErr == nil {
					totalInTokens += cropResp.InputTokens
					totalOutTokens += cropResp.OutputTokens
					if strings.TrimSpace(cropResp.Text) != "" {
						cropDoc := ParseDocumentText(filename, cropResp.Text)
						if mergeOCRHeaderFields(doc, cropDoc) {
							headerImproved = true
						}
						rawCombined += "\n\n--- " + label + " ---\n" + cropResp.Text
					}
				}
			}

			if doc.Header.Number == "" || doc.Header.Date == "" || doc.Header.Seller.Name == "" || doc.Header.Buyer.Name == "" {
				runCropBand(0.22, 0.52, "Header Crop Recognition")
			}
			if ocrQuality == OCRQualitySlow && (doc.Header.Seller.INN == "" || doc.Header.Buyer.INN == "" ||
				doc.Header.Seller.KPP == "" || doc.Header.Buyer.KPP == "" ||
				doc.Header.Seller.Name == "" || doc.Header.Buyer.Name == "") {
				runCropBand(0.00, 0.38, "Top Header Crop Recognition")
			}
		}

		doc.Quality.SourceFile = filename
		doc.Quality.PageCount = pageCount
		doc.Quality.Mode = ModeOCRAlgo
		doc.Quality.RawNotes = truncateRunes(rawCombined, 8000)
		doc.Quality.InputTokens = totalInTokens
		doc.Quality.OutputTokens = totalOutTokens
		if modelUsed != "" {
			doc.Quality.Model = modelUsed + " + algo"
		} else {
			doc.Quality.Model = "ocr + algo"
		}
		VerifyAgainstText(doc, rawCombined)
		if headerImproved {
			if doc.Quality.Verify == nil {
				doc.Quality.Verify = &VerifyMeta{}
			}
			doc.Quality.Verify.Attempted = true
			doc.Quality.Verify.Improved = true
			doc.Quality.Verify.Notes = "добор реквизитов шапки по фрагменту скана"
		}
		appendPipelineWarnings(doc)
		return doc, nil
	}

	if r.opts.TwoStageOCR && !useVectorText {
		ocrPrompt := strings.TrimSpace(r.opts.OCRPrompt)
		if ocrPrompt == "" {
			ocrPrompt = "Text Recognition:"
		}
		var pageTexts []string
		var lastModel string
		for _, pageImg := range visionPages {
			b64 := base64.StdEncoding.EncodeToString(pageImg)
			ocrReq := llm.ChatRequest{
				Messages: []llm.Message{{
					Role: llm.RoleUser,
					Parts: []llm.Part{
						llm.TextPart(ocrPrompt),
						llm.ImagePart(b64, visionMIME),
					},
				}},
				Temperature: r.opts.Temperature,
				MaxTokens:   r.opts.MaxTokens,
				JSON:        false,
			}
			ocrResp, inTok, outTok, ocrErr := r.runWithTruncationRetry(ctx, r.opts.Task, ocrReq)
			totalInTokens += inTok
			totalOutTokens += outTok
			if ocrErr != nil {
				return nil, fmt.Errorf("dococr: ошибка OCR-этапа %q: %w", filename, ocrErr)
			}
			if ocrResp.Truncated {
				anyLLMTruncated = true
			}
			if ocrResp.Model != "" {
				lastModel = ocrResp.Model
			}
			if strings.TrimSpace(ocrResp.Text) != "" {
				pageTexts = append(pageTexts, ocrResp.Text)
			}
		}
		combinedOCR := strings.Join(pageTexts, "\n\n")
		if strings.TrimSpace(combinedOCR) == "" {
			return nil, fmt.Errorf("dococr: OCR-модель вернула пустой текст для %q", filename)
		}

		jsonReq := llm.ChatRequest{
			System:      systemPrompt,
			Messages:    []llm.Message{{Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart(buildTextPrompt(filename, pageTexts))}}},
			Temperature: r.opts.Temperature,
			MaxTokens:   r.opts.MaxTokens,
			JSON:        true,
		}
		jsonResp, inTok, outTok, jsonErr := r.runWithTruncationRetry(ctx, textTask, jsonReq)
		totalInTokens += inTok
		totalOutTokens += outTok
		if jsonErr != nil {
			return nil, fmt.Errorf("dococr: ошибка структурирования %q: %w", filename, jsonErr)
		}
		doc, parseErr := ParseLLMResponse(jsonResp.Text)
		structModel := jsonResp.Model
		if (jsonResp.Truncated || parseErr != nil) && len(pageTexts) > 1 {
			chunkDoc, chModel, chIn, chOut, chTrunc, chErr := r.recognizeTextChunks(ctx, textTask, filename, pageTexts, r.opts.Temperature, max(r.opts.MaxTokens, 16384))
			totalInTokens += chIn
			totalOutTokens += chOut
			if chErr == nil && chunkDoc != nil {
				doc = chunkDoc
				parseErr = nil
				if chModel != "" {
					structModel = chModel
				}
				if chTrunc {
					anyLLMTruncated = true
				}
			} else if jsonResp.Truncated {
				anyLLMTruncated = true
			}
		} else if jsonResp.Truncated {
			anyLLMTruncated = true
		}
		if parseErr != nil {
			return nil, fmt.Errorf("dococr: %q: %w", filename, parseErr)
		}
		doc.Quality.SourceFile = filename
		doc.Quality.PageCount = pageCount
		doc.Quality.Mode = ModeTwoStageOCR
		doc.Quality.InputTokens = totalInTokens
		doc.Quality.OutputTokens = totalOutTokens
		if lastModel != "" && structModel != "" {
			doc.Quality.Model = lastModel + " -> " + structModel
		} else if structModel != "" {
			doc.Quality.Model = structModel
		} else {
			doc.Quality.Model = lastModel
		}
		VerifyAgainstText(doc, combinedOCR)
		if r.opts.VerifyWithOCR {
			doc, _ = r.VerifyDocument(ctx, doc, filename, data, combinedOCR)
		}
		appendPipelineWarnings(doc)
		return doc, nil
	}

	req := llm.ChatRequest{
		System:      systemPrompt,
		Messages:    []llm.Message{{Role: llm.RoleUser, Parts: parts}},
		Temperature: r.opts.Temperature,
		MaxTokens:   r.opts.MaxTokens,
		JSON:        true,
	}

	resp, inTok, outTok, err := r.runWithTruncationRetry(ctx, task, req)
	totalInTokens += inTok
	totalOutTokens += outTok
	if err != nil && mime == "application/pdf" && !useVectorText {
		// Если OpenAI-compatible/локальный сервер отклонил raw PDF — пробуем растеризовать страницы в PNG.
		if rend, rErr := renderPDFPagesToPNGWithWidth(ctx, data, r.opts.MaxPDFPages, pdfRenderWidth); rErr == nil && len(rend.Pages) > 0 {
			visionPages = rend.Pages
			visionMIME = "image/png"
			pageCount = len(rend.Pages)
			pdfTruncated = rend.Truncated
			pdfTotalPages = rend.TotalPages
			req.Messages = []llm.Message{{
				Role:  llm.RoleUser,
				Parts: buildVisionImageParts(buildVisionPrompt(filename, nil), visionPages, "image/png"),
			}}
			resp, inTok, outTok, err = r.runWithTruncationRetry(ctx, task, req)
			totalInTokens += inTok
			totalOutTokens += outTok
		}
	}
	if err != nil {
		return nil, fmt.Errorf("dococr: ошибка распознавания %q: %w", filename, err)
	}

	doc, parseErr := ParseLLMResponse(resp.Text)
	usedModel := resp.Model
	if resp.Truncated || (parseErr != nil && resp.Truncated) {
		if useVectorText && len(textPages) > 1 {
			chunkDoc, chModel, chIn, chOut, chTrunc, chErr := r.recognizeTextChunks(ctx, task, filename, textPages, r.opts.Temperature, max(r.opts.MaxTokens, 16384))
			totalInTokens += chIn
			totalOutTokens += chOut
			if chErr == nil && chunkDoc != nil {
				doc = chunkDoc
				parseErr = nil
				if chModel != "" {
					usedModel = chModel
				}
				if chTrunc {
					anyLLMTruncated = true
				}
			} else {
				anyLLMTruncated = true
			}
		} else if !useVectorText {
			if len(visionPages) == 1 && mime == "application/pdf" {
				if rend, rErr := renderPDFPagesToPNGWithWidth(ctx, data, r.opts.MaxPDFPages, pdfRenderWidth); rErr == nil && len(rend.Pages) > 0 {
					visionPages = rend.Pages
					visionMIME = "image/png"
					pageCount = len(rend.Pages)
					pdfTruncated = rend.Truncated
					pdfTotalPages = rend.TotalPages
				}
			}
			if len(visionPages) > 1 {
				chunkDoc, chModel, chIn, chOut, chTrunc, chErr := r.recognizeVisionChunks(ctx, task, filename, visionPages, visionMIME, r.opts.Temperature, max(r.opts.MaxTokens, 16384))
				totalInTokens += chIn
				totalOutTokens += chOut
				if chErr == nil && chunkDoc != nil {
					doc = chunkDoc
					parseErr = nil
					if chModel != "" {
						usedModel = chModel
					}
					if chTrunc {
						anyLLMTruncated = true
					}
				} else {
					anyLLMTruncated = true
				}
			} else {
				anyLLMTruncated = true
			}
		} else {
			anyLLMTruncated = true
		}
	}
	if parseErr != nil {
		return nil, fmt.Errorf("dococr: %q: %w", filename, parseErr)
	}

	doc.Quality.SourceFile = filename
	doc.Quality.PageCount = pageCount
	doc.Quality.Mode = mode
	doc.Quality.Model = usedModel
	doc.Quality.InputTokens = totalInTokens
	doc.Quality.OutputTokens = totalOutTokens

	if sourceText != "" {
		VerifyAgainstText(doc, sourceText)
	} else {
		Validate(doc)
	}
	if r.opts.VerifyWithOCR {
		doc, _ = r.VerifyDocument(ctx, doc, filename, data, sourceText)
	}
	appendPipelineWarnings(doc)
	return doc, nil
}

// RecognizeBatch распознаёт набор файлов, не останавливаясь на ошибке отдельного файла.
func (r *Recognizer) RecognizeBatch(ctx context.Context, paths []string, opts BatchOptions) (*BatchResult, error) {
	if len(paths) == 0 {
		return &BatchResult{}, nil
	}
	workers := opts.Concurrency
	if workers <= 0 {
		workers = 2
	}
	if workers > len(paths) {
		workers = len(paths)
	}

	type slot struct {
		doc *Document
		err *FileError
	}
	slots := make([]slot, len(paths))

	jobs := make(chan int, len(paths))
	for i := range paths {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				if ctx.Err() != nil {
					slots[idx] = slot{err: &FileError{File: paths[idx], Error: ctx.Err().Error()}}
					continue
				}
				doc, err := r.RecognizeFile(ctx, paths[idx])
				if err != nil {
					slots[idx] = slot{err: &FileError{File: paths[idx], Error: err.Error()}}
				} else {
					slots[idx] = slot{doc: doc}
				}
			}
		}()
	}
	wg.Wait()

	out := &BatchResult{
		Documents: make([]*Document, 0, len(paths)),
	}
	for _, s := range slots {
		if s.err != nil {
			out.Errors = append(out.Errors, *s.err)
		} else if s.doc != nil {
			out.Documents = append(out.Documents, s.doc)
		}
	}
	return out, nil
}

func hasMeaningfulText(pages []string) bool {
	total := 0
	for _, p := range pages {
		total += len([]rune(strings.TrimSpace(p)))
	}
	return total >= 20
}

func buildVisionImageParts(prompt string, pages [][]byte, mime string) []llm.Part {
	parts := make([]llm.Part, 0, len(pages)+1)
	parts = append(parts, llm.TextPart(prompt))
	for _, p := range pages {
		parts = append(parts, llm.ImagePart(base64.StdEncoding.EncodeToString(p), mime))
	}
	return parts
}

func ocrItemsRichness(items []LineItem) int {
	if len(items) == 0 {
		return 0
	}
	score := len(items) * 10
	for _, it := range items {
		if it.Quantity.IsPositive() {
			score += 2
		}
		if it.Price.IsPositive() {
			score++
		}
		if it.AmountWithoutVAT.IsPositive() {
			score++
		}
		if it.VATAmount.IsPositive() {
			score++
		}
		if it.AmountWithVAT.IsPositive() {
			score += 2
		}
	}
	return score
}

func mergeOCRHeaderFields(dst, src *Document) bool {
	if dst == nil || src == nil {
		return false
	}
	improved := false
	if dst.Header.Number == "" && src.Header.Number != "" {
		dst.Header.Number = src.Header.Number
		improved = true
	}
	if dst.Header.Date == "" && src.Header.Date != "" {
		dst.Header.Date = src.Header.Date
		improved = true
	}
	if mergeCounterpartyFields(&dst.Header.Seller, src.Header.Seller) {
		improved = true
	}
	if mergeCounterpartyFields(&dst.Header.Buyer, src.Header.Buyer) {
		improved = true
	}
	return improved
}

func mergeCounterpartyFields(dst *Counterparty, src Counterparty) bool {
	improved := false
	if dst.Name == "" && src.Name != "" {
		dst.Name = src.Name
		improved = true
	}
	if dst.INN == "" && src.INN != "" && ValidateINN(src.INN) == nil {
		dst.INN = src.INN
		improved = true
	}
	if dst.KPP == "" && src.KPP != "" {
		dst.KPP = src.KPP
		improved = true
	}
	if dst.Account == "" && src.Account != "" {
		dst.Account = src.Account
		improved = true
	}
	if dst.BIK == "" && src.BIK != "" {
		dst.BIK = src.BIK
		improved = true
	}
	return improved
}

func (r *Recognizer) runWithTruncationRetry(ctx context.Context, task string, req llm.ChatRequest) (resp llm.ChatResponse, inTok, outTok int, err error) {
	if req.MaxTokens <= 0 {
		req.MaxTokens = llm.DefaultDocMaxTokens
	}
	resp, err = r.client.Run(ctx, task, req)
	if err != nil {
		return llm.ChatResponse{}, 0, 0, err
	}
	inTok += resp.InputTokens
	outTok += resp.OutputTokens
	if !resp.Truncated {
		return resp, inTok, outTok, nil
	}

	nextMax := req.MaxTokens * 2
	if nextMax < 16384 {
		nextMax = 16384
	}
	if nextMax > 65536 {
		nextMax = 65536
	}
	if nextMax > req.MaxTokens {
		retryReq := req
		retryReq.MaxTokens = nextMax
		if retryResp, rErr := r.client.Run(ctx, task, retryReq); rErr == nil {
			inTok += retryResp.InputTokens
			outTok += retryResp.OutputTokens
			return retryResp, inTok, outTok, nil
		}
	}
	return resp, inTok, outTok, nil
}

func (r *Recognizer) recognizeTextChunks(ctx context.Context, task, filename string, pages []string, temp float64, maxTok int) (*Document, string, int, int, bool, error) {
	if len(pages) == 0 {
		return nil, "", 0, 0, false, fmt.Errorf("empty pages")
	}
	if len(pages) == 1 {
		req := llm.ChatRequest{
			System:      systemPrompt,
			Messages:    []llm.Message{{Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart(buildTextPrompt(filename, pages))}}},
			Temperature: temp,
			MaxTokens:   maxTok,
			JSON:        true,
		}
		resp, inTok, outTok, err := r.runWithTruncationRetry(ctx, task, req)
		if err != nil {
			return nil, "", inTok, outTok, resp.Truncated, err
		}
		doc, pErr := ParseLLMResponse(resp.Text)
		if pErr != nil {
			return nil, resp.Model, inTok, outTok, resp.Truncated, pErr
		}
		return doc, resp.Model, inTok, outTok, resp.Truncated, nil
	}

	mid := len(pages) / 2
	left, m1, in1, out1, tr1, err1 := r.recognizeTextChunks(ctx, task, filename, pages[:mid], temp, maxTok)
	right, m2, in2, out2, tr2, err2 := r.recognizeTextChunks(ctx, task, filename, pages[mid:], temp, maxTok)
	inTot := in1 + in2
	outTot := out1 + out2
	model := m1
	if model == "" {
		model = m2
	}
	if err1 != nil && err2 != nil {
		return nil, model, inTot, outTot, tr1 || tr2, err1
	}
	if err1 != nil {
		return right, model, inTot, outTot, true, nil
	}
	if err2 != nil {
		return left, model, inTot, outTot, true, nil
	}
	return mergeChunkDocuments([]*Document{left, right}), model, inTot, outTot, tr1 || tr2, nil
}

func (r *Recognizer) recognizeVisionChunks(ctx context.Context, task, filename string, pages [][]byte, mime string, temp float64, maxTok int) (*Document, string, int, int, bool, error) {
	if len(pages) == 0 {
		return nil, "", 0, 0, false, fmt.Errorf("empty vision pages")
	}
	if len(pages) == 1 {
		req := llm.ChatRequest{
			System:      systemPrompt,
			Messages:    []llm.Message{{Role: llm.RoleUser, Parts: buildVisionImageParts(buildVisionPrompt(filename, nil), pages, mime)}},
			Temperature: temp,
			MaxTokens:   maxTok,
			JSON:        true,
		}
		resp, inTok, outTok, err := r.runWithTruncationRetry(ctx, task, req)
		if err != nil {
			return nil, "", inTok, outTok, resp.Truncated, err
		}
		doc, pErr := ParseLLMResponse(resp.Text)
		if pErr != nil {
			return nil, resp.Model, inTok, outTok, resp.Truncated, pErr
		}
		return doc, resp.Model, inTok, outTok, resp.Truncated, nil
	}

	mid := len(pages) / 2
	left, m1, in1, out1, tr1, err1 := r.recognizeVisionChunks(ctx, task, filename, pages[:mid], mime, temp, maxTok)
	right, m2, in2, out2, tr2, err2 := r.recognizeVisionChunks(ctx, task, filename, pages[mid:], mime, temp, maxTok)
	inTot := in1 + in2
	outTot := out1 + out2
	model := m1
	if model == "" {
		model = m2
	}
	if err1 != nil && err2 != nil {
		return nil, model, inTot, outTot, tr1 || tr2, err1
	}
	if err1 != nil {
		return right, model, inTot, outTot, true, nil
	}
	if err2 != nil {
		return left, model, inTot, outTot, true, nil
	}
	return mergeChunkDocuments([]*Document{left, right}), model, inTot, outTot, tr1 || tr2, nil
}

func mergeChunkDocuments(chunks []*Document) *Document {
	var valid []*Document
	for _, c := range chunks {
		if c != nil {
			valid = append(valid, c)
		}
	}
	if len(valid) == 0 {
		return &Document{}
	}
	if len(valid) == 1 {
		return valid[0]
	}

	out := &Document{
		Header: valid[0].Header,
		Quality: valid[0].Quality,
	}
	seenItems := make(map[string]bool)
	lastLineNo := 0

	for ci, c := range valid {
		if ci > 0 {
			if (out.Header.DocType == "" || out.Header.DocType == DocTypeOther) && c.Header.DocType != "" && c.Header.DocType != DocTypeOther {
				out.Header.DocType = c.Header.DocType
			}
			if out.Header.Number == "" && c.Header.Number != "" {
				out.Header.Number = c.Header.Number
			}
			if out.Header.Date == "" && c.Header.Date != "" {
				out.Header.Date = c.Header.Date
			}
			if out.Header.Currency == "" && c.Header.Currency != "" {
				out.Header.Currency = c.Header.Currency
			}
			if out.Header.Contract == "" && c.Header.Contract != "" {
				out.Header.Contract = c.Header.Contract
			}
			if out.Header.PaymentPurpose == "" && c.Header.PaymentPurpose != "" {
				out.Header.PaymentPurpose = c.Header.PaymentPurpose
			}
			mergeCounterpartyFields(&out.Header.Seller, c.Header.Seller)
			mergeCounterpartyFields(&out.Header.Buyer, c.Header.Buyer)
			if !c.Header.Totals.TotalWithVAT.IsZero() || !c.Header.Totals.AmountWithoutVAT.IsZero() || !c.Header.Totals.VATAmount.IsZero() {
				out.Header.Totals = c.Header.Totals
			}
		}

		chunkKeys := make([]string, 0, len(c.Items))
		for _, it := range c.Items {
			normKey := fmt.Sprintf("%d|%s|%s|%s|%s",
				it.LineNo,
				strings.ToLower(strings.TrimSpace(it.Name)),
				it.Quantity.String(),
				it.Price.String(),
				it.AmountWithVAT.String(),
			)
			if ci > 0 && it.LineNo > 0 && seenItems[normKey] {
				continue
			}
			if it.LineNo <= lastLineNo {
				it.LineNo = lastLineNo + 1
			}
			lastLineNo = it.LineNo
			out.Items = append(out.Items, it)
			chunkKeys = append(chunkKeys, normKey)
		}
		for _, k := range chunkKeys {
			seenItems[k] = true
		}
		out.Warnings = append(out.Warnings, c.Warnings...)
	}
	return out
}
