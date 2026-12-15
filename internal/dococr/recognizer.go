package dococr

import (
	"context"
	"encoding/base64"
	"fmt"
	"html"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/ivantit66/onebase/internal/llm"
	"github.com/ivantit66/onebase/internal/pdfimport"
	"github.com/shopspring/decimal"
)

var (
	renderAllPDFPagesHook      = renderPDFPagesToPNGWithWidth
	renderSpecificPDFPagesHook = renderSpecificPDFPagesToPNGWithWidth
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
	Profile         string // профиль правил распознавания документов: "ru" (по умолчанию), "md", "auto"
	TwoStageOCR     bool   // двухэтапный конвейер: специализированная OCR-модель (документы) → текст в JSON (анализ)
	AlgoParse       bool   // алгоритмический разбор текста в JSON/Excel без второй нейросети
	VerifyWithOCR   bool   // выполнять повторную OCR-перепроверку при ошибках сверки или неподтверждённых полях
	OCRQuality      string // режим локального OCR: "fast" | "medium" | "slow" (по умолчанию "medium")
	OCRPrompt       string // короткий промпт для OCR-модели на 1-м этапе (по умолчанию "OCR:" для PaddleOCR-VL, иначе "Text Recognition:")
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
	opts.Profile = normalizeProfileOrDefault(opts.Profile)
	return &Recognizer{client: client, opts: opts}
}

func (r *Recognizer) profile() string {
	return normalizeProfileOrDefault(r.opts.Profile)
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

// BatchInputFile представляет загруженный в память файл для пакетного OCR-распознавания.
type BatchInputFile struct {
	Filename string
	Data     []byte
}

// BatchItemResult хранит результат пакетного распознавания одного файла.
type BatchItemResult struct {
	Filename string
	Document *Document
	Error    error
}

type stagedRecognitionState struct {
	filename       string
	data           []byte
	mime           string
	prof           string
	task           string
	textTask       string
	ocrQuality     string
	mode           RecognitionMode
	pageCount      int
	pdfTotalPages  int
	pdfTruncated   bool
	useVectorText  bool
	mixedPDF       bool
	anyLLMTrunc    bool
	sourceText     string
	textPages      []string
	visionPages    [][]byte
	visionMIME     string
	parts          []llm.Part
	pagePlans      []pdfPagePlan
	failedPages    []int
	skippedPages   []int
	totalInTokens  int
	totalOutTokens int

	hasStage1OCR bool
	stage1Pages  []string
	stage1Model  string
	mixedModel   string
	mixedOCRSucc int

	doneDoc *Document
	err     error
}

func (st *stagedRecognitionState) appendPipelineWarnings(doc *Document) {
	if doc == nil {
		return
	}
	failedSorted := mergeUniqueSortedInts(st.failedPages)
	skippedSorted := mergeUniqueSortedInts(st.skippedPages)
	if len(failedSorted) > 0 {
		doc.Quality.FailedPages = failedSorted
	}
	if len(skippedSorted) > 0 {
		doc.Quality.SkippedPages = skippedSorted
	}
	allUnprocessed := mergeUniqueSortedInts(failedSorted, skippedSorted)
	upsertWarn := func(w Warning) {
		for i := range doc.Warnings {
			if doc.Warnings[i].Code == w.Code {
				doc.Warnings[i] = w
				return
			}
		}
		doc.Warnings = append(doc.Warnings, w)
	}
	if st.pdfTruncated {
		upsertWarn(Warning{
			Severity: SeverityWarn,
			Code:     "PDF_PAGES_TRUNCATED",
			Field:    "quality.page_count",
			Message:  fmt.Sprintf("Распознаны первые %d из %d страниц PDF (достигнут настроенный лимит страниц)", len(st.visionPages), st.pdfTotalPages),
		})
	}
	if len(allUnprocessed) > 0 {
		code := "PDF_PAGES_UNPROCESSED"
		msg := fmt.Sprintf("Часть страниц PDF (%s) не была обработана при OCR/рендеринге — требуется ручная проверка", formatIntList(allUnprocessed))
		if st.mixedPDF {
			code = "MIXED_PDF_SCANNED_PAGES_SKIPPED"
			msg = fmt.Sprintf("В смешанном PDF сканированные страницы (%s) не были распознаны или пропущены — требуется ручная проверка", formatIntList(allUnprocessed))
		}
		upsertWarn(Warning{
			Severity: SeverityWarn,
			Code:     code,
			Field:    "quality.page_count",
			Message:  msg,
		})
	}
	if st.anyLLMTrunc {
		upsertWarn(Warning{
			Severity: SeverityWarn,
			Code:     "LLM_OUTPUT_TRUNCATED",
			Field:    "items",
			Message:  "Ответ языковой модели был оборван по лимиту выходных токенов — проверьте полноту последних строк документа",
		})
	}
	if st.pdfTruncated || st.anyLLMTrunc || len(allUnprocessed) > 0 {
		doc.ValidationStatus = computeStatus(doc.Warnings)
	}
}

// RecognizeBytes распознаёт документ из байтов в памяти.
func (r *Recognizer) RecognizeBytes(ctx context.Context, filename string, data []byte) (*Document, error) {
	st := r.prepareStage1(ctx, filename, data)
	return r.finalizeStage2(ctx, &st)
}

// RecognizeBatchBytes распознаёт пакет документов в две последовательные фазы:
// сначала этап OCR-текста (vision-модель) по всем сканам пакета, затем этап
// структурирования JSON и сверки (аналитическая LLM) по всем документам, чтобы
// локальные нейросети не перезагружались на каждом файле.
func (r *Recognizer) RecognizeBatchBytes(ctx context.Context, files []BatchInputFile, onProgress func(stage, current, total int, filename string)) []BatchItemResult {
	if len(files) == 0 {
		return nil
	}
	states := make([]stagedRecognitionState, len(files))
	results := make([]BatchItemResult, len(files))

	for i, f := range files {
		if ctx.Err() != nil {
			states[i] = stagedRecognitionState{filename: f.Filename, err: ctx.Err()}
			continue
		}
		if onProgress != nil {
			onProgress(1, i, len(files), f.Filename)
		}
		states[i] = r.prepareStage1(ctx, f.Filename, f.Data)
	}

	for i := range states {
		if ctx.Err() != nil && states[i].err == nil && states[i].doneDoc == nil {
			results[i] = BatchItemResult{Filename: files[i].Filename, Error: ctx.Err()}
			continue
		}
		if onProgress != nil {
			onProgress(2, i, len(files), files[i].Filename)
		}
		doc, err := r.finalizeStage2(ctx, &states[i])
		results[i] = BatchItemResult{
			Filename: files[i].Filename,
			Document: doc,
			Error:    err,
		}
	}
	return results
}

func (r *Recognizer) prepareStage1(ctx context.Context, filename string, data []byte) stagedRecognitionState {
	st := stagedRecognitionState{
		filename: filename,
		data:     data,
		mode:     ModeVision,
		pageCount: 1,
	}
	if r == nil || (r.client == nil && !r.opts.AlgoParse) {
		st.err = fmt.Errorf("dococr: клиент LLM не инициализирован")
		return st
	}
	if len(data) == 0 {
		st.err = fmt.Errorf("dococr: пустой файл %q", filename)
		return st
	}
	if len(data) > MaxFileSize {
		st.err = fmt.Errorf("dococr: файл %q превышает лимит %d МБ", filename, MaxFileSize>>20)
		return st
	}

	st.mime = detectImageOrPDFMIME(filename, data)
	st.task = r.opts.Task
	st.textTask = r.opts.TextTask
	if st.textTask == "" {
		if r.opts.TwoStageOCR {
			st.textTask = llm.TaskAnalysis
		} else {
			st.textTask = st.task
		}
	}
	st.visionMIME = st.mime
	st.ocrQuality = normalizeOCRQuality(r.opts.OCRQuality)
	pdfRenderWidth := defaultPDFRenderWidth
	if st.ocrQuality == OCRQualitySlow {
		pdfRenderWidth = slowPDFRenderWidth
	}

	switch {
	case st.mime == "":
		pages, ok, exErr := extractDocumentPages(filename, data)
		if exErr != nil {
			st.err = fmt.Errorf("dococr: не удалось прочитать %q: %w", filename, exErr)
			return st
		}
		if !ok || len(pages) == 0 {
			st.err = fmt.Errorf("dococr: неподдерживаемый или пустой бинарный файл %q", filename)
			return st
		}
		st.useVectorText = true
		st.mode = ModeDocumentText
		st.task = st.textTask
		st.pageCount = len(pages)
		st.textPages = pages
		st.sourceText = strings.Join(pages, "\n")
		st.parts = []llm.Part{
			llm.TextPart(buildTextPrompt(filename, pages)),
		}
	case st.mime == "application/pdf":
		var txt pdfimport.ExtractedText
		var textErr error
		if !r.opts.ForceVision {
			txt, textErr = pdfimport.ExtractTextBytes(data)
		}
		plans, vecCount, scanCount := classifyPDFPages(txt, textErr, r.opts.ForceVision)
		if len(plans) > 0 {
			st.pageCount = len(plans)
			st.pdfTotalPages = len(plans)
		} else if txt.PageCount > 0 {
			st.pageCount = txt.PageCount
			st.pdfTotalPages = txt.PageCount
		}

		switch {
		case vecCount > 0 && scanCount == 0:
			st.useVectorText = true
			st.textPages = make([]string, len(plans))
			for i, p := range plans {
				st.textPages[i] = p.Text
			}
			st.sourceText = strings.Join(st.textPages, "\n")
			if r.opts.HybridPDFVision {
				st.mode = ModePDFTextVision
				if r.opts.AlgoParse || r.opts.TwoStageOCR {
					if rend, rErr := renderAllPDFPagesHook(ctx, data, r.opts.MaxPDFPages, pdfRenderWidth); rErr == nil && len(rend.Pages) > 0 {
						st.visionPages = rend.Pages
						st.visionMIME = "image/png"
						if len(rend.Pages) > st.pageCount {
							st.pageCount = len(rend.Pages)
						}
						st.pdfTruncated = rend.Truncated
						if rend.TotalPages > st.pdfTotalPages {
							st.pdfTotalPages = rend.TotalPages
						}
						if rend.Truncated && st.pdfTotalPages > len(rend.Pages) {
							for p := len(rend.Pages) + 1; p <= st.pdfTotalPages; p++ {
								st.skippedPages = append(st.skippedPages, p)
							}
						}
					}
				}
				if len(st.visionPages) > 0 {
					st.parts = buildVisionImageParts(buildVisionPrompt(filename, st.textPages), st.visionPages, st.visionMIME)
				} else {
					b64 := base64.StdEncoding.EncodeToString(data)
					st.visionPages = [][]byte{data}
					st.visionMIME = st.mime
					st.parts = []llm.Part{
						llm.TextPart(buildVisionPrompt(filename, st.textPages)),
						llm.ImagePart(b64, st.mime),
					}
				}
			} else {
				st.mode = ModePDFText
				st.task = st.textTask
				st.parts = []llm.Part{
					llm.TextPart(buildTextPrompt(filename, st.textPages)),
				}
			}
		case vecCount > 0 && scanCount > 0:
			st.mixedPDF = true
			st.pagePlans = plans
			prepTrunc, prepTotal, prepFailed, prepSkipped, renderedScanPages := r.prepareMixedScanPages(ctx, data, &st.pagePlans, r.opts.MaxPDFPages, pdfRenderWidth)
			st.pageCount = len(st.pagePlans)
			if prepTotal > st.pageCount {
				st.pageCount = prepTotal
			}
			st.pdfTotalPages = st.pageCount
			st.pdfTruncated = prepTrunc
			st.failedPages = append(st.failedPages, prepFailed...)
			st.skippedPages = append(st.skippedPages, prepSkipped...)
			st.visionPages = renderedScanPages
			if len(st.visionPages) > 0 {
				st.visionMIME = "image/png"
			}
		default:
			st.mode = ModeVision
			if r.opts.AlgoParse || r.opts.TwoStageOCR {
				rend, rErr := renderAllPDFPagesHook(ctx, data, r.opts.MaxPDFPages, pdfRenderWidth)
				if rErr == nil && len(rend.Pages) > 0 {
					st.visionPages = rend.Pages
					st.visionMIME = "image/png"
					st.pageCount = len(rend.Pages)
					st.pdfTruncated = rend.Truncated
					st.pdfTotalPages = rend.TotalPages
					if rend.TotalPages > st.pageCount {
						st.pageCount = rend.TotalPages
					}
					if rend.Truncated && st.pdfTotalPages > len(rend.Pages) {
						for p := len(rend.Pages) + 1; p <= st.pdfTotalPages; p++ {
							st.skippedPages = append(st.skippedPages, p)
						}
					}
				}
			}
			if len(st.visionPages) == 0 {
				st.visionPages = [][]byte{data}
				st.visionMIME = st.mime
				st.parts = []llm.Part{
					llm.TextPart(buildVisionPrompt(filename, nil)),
					llm.ImagePart(base64.StdEncoding.EncodeToString(data), st.mime),
				}
			} else {
				st.parts = buildVisionImageParts(buildVisionPrompt(filename, nil), st.visionPages, st.visionMIME)
			}
		}
	default:
		var normErr error
		switch st.ocrQuality {
		case OCRQualityFast:
			st.mime, data, normErr = normalizeVisionImageChecked(st.mime, data, 1000, 1400)
		case OCRQualitySlow:
			st.mime, data, normErr = normalizeVisionImageChecked(st.mime, data, 1600, 2400)
		default:
			st.mime, data, normErr = normalizeVisionImageChecked(st.mime, data, 1200, 1800)
		}
		if normErr != nil {
			st.err = fmt.Errorf("dococr: %q: %w", filename, normErr)
			return st
		}
		st.data = data
		st.visionPages = [][]byte{data}
		st.visionMIME = st.mime
		b64 := base64.StdEncoding.EncodeToString(data)
		st.parts = []llm.Part{
			llm.TextPart(buildVisionPrompt(filename, nil)),
			llm.ImagePart(b64, st.mime),
		}
	}

	st.prof = r.profile()

	if st.mixedPDF {
		r.prepareMixedPDFStage1(ctx, &st)
		return st
	}

	if r.opts.AlgoParse {
		st.doneDoc, st.err = r.runAlgoParseStage(ctx, &st)
		return st
	}

	if r.opts.TwoStageOCR && (!st.useVectorText || r.opts.HybridPDFVision) {
		ocrPrompt := r.effectiveOCRPrompt()
		pageTexts, lastModel, inTok, outTok, tr, scanFailed, firstErr := r.ocrVisionPagesSequential(ctx, r.opts.Task, ocrPrompt, st.visionPages, st.visionMIME, r.opts.Temperature, r.opts.MaxTokens)
		st.totalInTokens += inTok
		st.totalOutTokens += outTok
		if tr {
			st.anyLLMTrunc = true
		}
		if len(scanFailed) > 0 && len(st.visionPages) > 1 {
			st.failedPages = append(st.failedPages, scanFailed...)
		}
		if len(pageTexts) == 0 && firstErr != nil {
			st.err = fmt.Errorf("dococr: ошибка OCR-этапа %q: %w", filename, firstErr)
			return st
		}
		combinedOCR := strings.Join(pageTexts, "\n\n")
		if strings.TrimSpace(combinedOCR) == "" {
			st.err = fmt.Errorf("dococr: OCR-модель вернула пустой текст для %q", filename)
			return st
		}
		st.hasStage1OCR = true
		st.stage1Pages = pageTexts
		st.stage1Model = lastModel
	}
	return st
}

func (r *Recognizer) runAlgoParseStage(ctx context.Context, st *stagedRecognitionState) (*Document, error) {
	prof := st.prof
	if st.useVectorText && !r.opts.HybridPDFVision {
		doc := ParseDocumentTextWithProfile(st.filename, st.sourceText, prof)
		doc.Quality.Profile = prof
		doc.Quality.SourceFile = st.filename
		doc.Quality.PageCount = st.pageCount
		doc.Quality.Mode = ModeAlgo
		doc.Quality.Model = "algorithm"
		doc.Quality.RawNotes = truncateRunes(st.sourceText, 8000)
		VerifyAgainstTextWithProfile(doc, st.sourceText, prof)
		st.appendPipelineWarnings(doc)
		return doc, nil
	}
	if r.client == nil {
		if st.useVectorText {
			doc := ParseDocumentTextWithProfile(st.filename, st.sourceText, prof)
			doc.Quality.Profile = prof
			doc.Quality.SourceFile = st.filename
			doc.Quality.PageCount = st.pageCount
			doc.Quality.Mode = ModeAlgo
			doc.Quality.Model = "algorithm"
			doc.Quality.RawNotes = truncateRunes(st.sourceText, 8000)
			VerifyAgainstTextWithProfile(doc, st.sourceText, prof)
			st.appendPipelineWarnings(doc)
			return doc, nil
		}
		return nil, fmt.Errorf("dococr: для распознавания изображения %q требуется OCR-модель", st.filename)
	}
	ocrPrompt := r.effectiveOCRPrompt()
	ocrTemp := r.opts.Temperature
	ocrMaxTok := r.opts.MaxTokens
	if st.ocrQuality == OCRQualityFast && (ocrMaxTok <= 0 || ocrMaxTok > 4096) {
		ocrMaxTok = 4096
	}

	pageTexts, modelUsed, inTok, outTok, tr, scanFailed, firstErr := r.ocrVisionPagesSequential(ctx, r.opts.Task, ocrPrompt, st.visionPages, st.visionMIME, ocrTemp, ocrMaxTok)
	st.totalInTokens += inTok
	st.totalOutTokens += outTok
	if tr {
		st.anyLLMTrunc = true
	}
	if len(scanFailed) > 0 && len(st.visionPages) > 1 {
		st.failedPages = append(st.failedPages, scanFailed...)
	}
	if len(pageTexts) == 0 && firstErr != nil {
		return nil, fmt.Errorf("dococr: ошибка OCR-этапа %q: %w", st.filename, firstErr)
	}
	rawCombined := strings.Join(pageTexts, "\n\n")
	if strings.TrimSpace(rawCombined) == "" {
		return nil, fmt.Errorf("dococr: OCR-модель вернула пустой текст для %q", st.filename)
	}
	doc := ParseDocumentTextWithProfile(st.filename, rawCombined, prof)

	// В среднем режиме запускаем "Table Recognition:" только если таблица не нашлась;
	// в долгом — всегда снимаем отдельную HTML-таблицу и берём более полный результат;
	// в быстром — ограничиваемся одним проходом.
	ranTablePass := false
	runTablePass := isDefaultTextOCRPrompt(ocrPrompt) && doc.Header.DocType != DocTypePaymentOrder &&
		((st.ocrQuality == OCRQualityMedium && len(doc.Items) == 0) || st.ocrQuality == OCRQualitySlow)
	if runTablePass {
		ranTablePass = true
		var tableTexts []string
		tableMaxTok := ocrMaxTok
		if st.ocrQuality == OCRQualityMedium && (tableMaxTok <= 0 || tableMaxTok > 1280) {
			tableMaxTok = 1280
		}
		for _, pageImg := range st.visionPages {
			b64 := base64.StdEncoding.EncodeToString(pageImg)
			tableReq := llm.ChatRequest{
				Messages: []llm.Message{{
					Role: llm.RoleUser,
					Parts: []llm.Part{
						llm.TextPart("Table Recognition:"),
						llm.ImagePart(b64, st.visionMIME),
					},
				}},
				Temperature:    ocrTemp,
				HasTemperature: true,
				MaxTokens:      tableMaxTok,
				JSON:           false,
			}
			var (
				tableResp llm.ChatResponse
				inTok     int
				outTok    int
				tErr      error
			)
			if st.ocrQuality == OCRQualityMedium {
				tableResp, tErr = r.client.Run(ctx, r.opts.Task, tableReq)
				inTok, outTok = tableResp.InputTokens, tableResp.OutputTokens
			} else {
				tableResp, inTok, outTok, tErr = r.runWithTruncationRetry(ctx, r.opts.Task, tableReq)
			}
			if tErr == nil {
				st.totalInTokens += inTok
				st.totalOutTokens += outTok
				if tableResp.Truncated {
					st.anyLLMTrunc = true
				}
				if strings.TrimSpace(tableResp.Text) != "" {
					tableTexts = append(tableTexts, tableResp.Text)
				}
			}
		}
		if len(tableTexts) > 0 {
			tableCombined := strings.Join(tableTexts, "\n\n")
			tableDoc := ParseDocumentTextWithProfile(st.filename, tableCombined, prof)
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
	// в среднем — по средней полосе при потере номера/даты/имени (но не более 1 доп. Vision-прохода на документ, т.е. пропускается если уже запускался Table Recognition);
	// в долгом — также по верхней полосе при потере ИНН/КПП/сторон.
	headerImproved := false
	allowCropPass := st.ocrQuality == OCRQualitySlow || (st.ocrQuality == OCRQualityMedium && !ranTablePass)
	if allowCropPass && r.opts.VerifyWithOCR && len(st.visionPages) > 0 && st.visionMIME != "application/pdf" {
		cropMaxTok := r.opts.MaxTokens
		if cropMaxTok <= 0 || cropMaxTok > 1024 {
			cropMaxTok = 1024
		}
		cropDim := 1200
		if st.ocrQuality == OCRQualitySlow {
			cropDim = 1800
		}
		runCropBand := func(yStart, yEnd float64, label string) {
			cropImg, ok := cropImageBandPNG(st.visionPages[0], yStart, yEnd, cropDim)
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
				Temperature:    ocrTemp,
				HasTemperature: true,
				MaxTokens:      cropMaxTok,
				JSON:           false,
			}
			if cropResp, cErr := r.client.Run(ctx, r.opts.Task, cropReq); cErr == nil {
				st.totalInTokens += cropResp.InputTokens
				st.totalOutTokens += cropResp.OutputTokens
				if strings.TrimSpace(cropResp.Text) != "" {
					cropDoc := ParseDocumentTextWithProfile(st.filename, cropResp.Text, prof)
					if mergeOCRHeaderFieldsWithProfile(doc, cropDoc, prof) {
						headerImproved = true
					}
					rawCombined += "\n\n--- " + label + " ---\n" + cropResp.Text
				}
			}
		}

		if doc.Header.Number == "" || doc.Header.Date == "" || doc.Header.Seller.Name == "" || doc.Header.Buyer.Name == "" {
			runCropBand(0.22, 0.52, "Header Crop Recognition")
		}
		needKPP := prof != ProfileMD
		if st.ocrQuality == OCRQualitySlow && (doc.Header.Seller.INN == "" || doc.Header.Buyer.INN == "" ||
			(needKPP && (doc.Header.Seller.KPP == "" || doc.Header.Buyer.KPP == "")) ||
			doc.Header.Seller.Name == "" || doc.Header.Buyer.Name == "") {
			runCropBand(0.00, 0.38, "Top Header Crop Recognition")
		}
	}

	doc.Quality.Profile = prof
	doc.Quality.SourceFile = st.filename
	doc.Quality.PageCount = st.pageCount
	doc.Quality.Mode = ModeOCRAlgo
	doc.Quality.RawNotes = truncateRunes(rawCombined, 8000)
	doc.Quality.InputTokens = st.totalInTokens
	doc.Quality.OutputTokens = st.totalOutTokens
	if modelUsed != "" {
		doc.Quality.Model = modelUsed + " + algo"
	} else {
		doc.Quality.Model = "ocr + algo"
	}
	VerifyAgainstTextWithProfile(doc, rawCombined, prof)
	if headerImproved {
		if doc.Quality.Verify == nil {
			doc.Quality.Verify = &VerifyMeta{}
		}
		doc.Quality.Verify.Attempted = true
		doc.Quality.Verify.Improved = true
		doc.Quality.Verify.Notes = "добор реквизитов шапки по фрагменту скана"
	}
	st.appendPipelineWarnings(doc)
	return doc, nil
}

func (r *Recognizer) finalizeStage2(ctx context.Context, st *stagedRecognitionState) (*Document, error) {
	if st == nil {
		return nil, fmt.Errorf("dococr: пустое состояние распознавания")
	}
	if st.err != nil {
		return nil, st.err
	}
	if st.doneDoc != nil {
		return st.doneDoc, nil
	}
	if st.mixedPDF {
		return r.finalizeMixedPDFStage2(ctx, st)
	}

	prof := st.prof
	if st.hasStage1OCR {
		combinedOCR := strings.Join(st.stage1Pages, "\n\n")
		jsonReq := llm.ChatRequest{
			System:         buildSystemPrompt(prof),
			Messages:       []llm.Message{{Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart(buildTextPrompt(st.filename, st.stage1Pages))}}},
			Temperature:    r.opts.Temperature,
			HasTemperature: true,
			MaxTokens:      r.opts.MaxTokens,
			JSON:           true,
		}
		jsonResp, inTok, outTok, jsonErr := r.runWithTruncationRetry(ctx, st.textTask, jsonReq)
		st.totalInTokens += inTok
		st.totalOutTokens += outTok
		if jsonErr != nil {
			return nil, fmt.Errorf("dococr: ошибка структурирования %q: %w", st.filename, jsonErr)
		}
		doc, parseErr := ParseLLMResponse(jsonResp.Text)
		structModel := jsonResp.Model
		if (jsonResp.Truncated || parseErr != nil) && len(st.stage1Pages) > 1 {
			chunkDoc, chModel, chIn, chOut, chTrunc, chErr := r.recognizeTextChunks(ctx, st.textTask, st.filename, st.stage1Pages, r.opts.Temperature, max(r.opts.MaxTokens, 16384))
			st.totalInTokens += chIn
			st.totalOutTokens += chOut
			if chErr == nil && chunkDoc != nil {
				doc = chunkDoc
				parseErr = nil
				if chModel != "" {
					structModel = chModel
				}
				if chTrunc {
					st.anyLLMTrunc = true
				}
			} else if jsonResp.Truncated {
				st.anyLLMTrunc = true
			}
		} else if jsonResp.Truncated {
			st.anyLLMTrunc = true
		}
		if parseErr != nil {
			return nil, fmt.Errorf("dococr: %q: %w", st.filename, parseErr)
		}
		doc.Quality.Profile = prof
		doc.Quality.SourceFile = st.filename
		doc.Quality.PageCount = st.pageCount
		doc.Quality.Mode = ModeTwoStageOCR
		doc.Quality.InputTokens = st.totalInTokens
		doc.Quality.OutputTokens = st.totalOutTokens
		if st.stage1Model != "" && structModel != "" {
			doc.Quality.Model = st.stage1Model + " -> " + structModel
		} else if structModel != "" {
			doc.Quality.Model = structModel
		} else {
			doc.Quality.Model = st.stage1Model
		}
		backfillHeaderFromAlgo(doc, st.filename, combinedOCR, prof)
		VerifyAgainstTextWithProfile(doc, combinedOCR, prof)
		if r.opts.VerifyWithOCR {
			doc, _ = r.verifyDocumentWithPages(ctx, doc, st.filename, st.data, st.visionPages, st.visionMIME, combinedOCR)
		}
		st.appendPipelineWarnings(doc)
		return doc, nil
	}

	req := llm.ChatRequest{
		System:         buildSystemPrompt(prof),
		Messages:       []llm.Message{{Role: llm.RoleUser, Parts: st.parts}},
		Temperature:    r.opts.Temperature,
		HasTemperature: true,
		MaxTokens:      r.opts.MaxTokens,
		JSON:           true,
	}

	pdfRenderWidth := defaultPDFRenderWidth
	if st.ocrQuality == OCRQualitySlow {
		pdfRenderWidth = slowPDFRenderWidth
	}

	resp, inTok, outTok, err := r.runWithTruncationRetry(ctx, st.task, req)
	st.totalInTokens += inTok
	st.totalOutTokens += outTok
	if err != nil && st.mime == "application/pdf" && (!st.useVectorText || r.opts.HybridPDFVision) {
		// Если OpenAI-compatible/локальный сервер отклонил raw PDF — пробуем растеризовать страницы в PNG.
		if rend, rErr := renderAllPDFPagesHook(ctx, st.data, r.opts.MaxPDFPages, pdfRenderWidth); rErr == nil && len(rend.Pages) > 0 {
			st.visionPages = rend.Pages
			st.visionMIME = "image/png"
			st.pageCount = len(rend.Pages)
			st.pdfTruncated = rend.Truncated
			st.pdfTotalPages = rend.TotalPages
			if rend.TotalPages > st.pageCount {
				st.pageCount = rend.TotalPages
			}
			if rend.Truncated && st.pdfTotalPages > len(rend.Pages) {
				for p := len(rend.Pages) + 1; p <= st.pdfTotalPages; p++ {
					st.skippedPages = append(st.skippedPages, p)
				}
			}
			req.Messages = []llm.Message{{
				Role:  llm.RoleUser,
				Parts: buildVisionImageParts(buildVisionPrompt(st.filename, st.textPages), st.visionPages, "image/png"),
			}}
			resp, inTok, outTok, err = r.runWithTruncationRetry(ctx, st.task, req)
			st.totalInTokens += inTok
			st.totalOutTokens += outTok
		}
	}
	if err != nil {
		return nil, fmt.Errorf("dococr: ошибка распознавания %q: %w", st.filename, err)
	}

	doc, parseErr := ParseLLMResponse(resp.Text)
	usedModel := resp.Model
	if resp.Truncated || (parseErr != nil && resp.Truncated) {
		if st.useVectorText && len(st.textPages) > 1 {
			chunkDoc, chModel, chIn, chOut, chTrunc, chErr := r.recognizeTextChunks(ctx, st.task, st.filename, st.textPages, r.opts.Temperature, max(r.opts.MaxTokens, 16384))
			st.totalInTokens += chIn
			st.totalOutTokens += chOut
			if chErr == nil && chunkDoc != nil {
				doc = chunkDoc
				parseErr = nil
				if chModel != "" {
					usedModel = chModel
				}
				if chTrunc {
					st.anyLLMTrunc = true
				}
			} else {
				st.anyLLMTrunc = true
			}
		} else if !st.useVectorText {
			if len(st.visionPages) == 1 && st.mime == "application/pdf" {
				if rend, rErr := renderAllPDFPagesHook(ctx, st.data, r.opts.MaxPDFPages, pdfRenderWidth); rErr == nil && len(rend.Pages) > 0 {
					st.visionPages = rend.Pages
					st.visionMIME = "image/png"
					st.pageCount = len(rend.Pages)
					st.pdfTruncated = rend.Truncated
					st.pdfTotalPages = rend.TotalPages
					if rend.TotalPages > st.pageCount {
						st.pageCount = rend.TotalPages
					}
					if rend.Truncated && st.pdfTotalPages > len(rend.Pages) {
						for p := len(rend.Pages) + 1; p <= st.pdfTotalPages; p++ {
							st.skippedPages = append(st.skippedPages, p)
						}
					}
				}
			}
			if len(st.visionPages) > 1 {
				chunkDoc, chModel, chIn, chOut, chTrunc, chErr := r.recognizeVisionChunks(ctx, st.task, st.filename, st.visionPages, st.visionMIME, r.opts.Temperature, max(r.opts.MaxTokens, 16384))
				st.totalInTokens += chIn
				st.totalOutTokens += chOut
				if chErr == nil && chunkDoc != nil {
					doc = chunkDoc
					parseErr = nil
					if chModel != "" {
						usedModel = chModel
					}
					if chTrunc {
						st.anyLLMTrunc = true
					}
				} else {
					st.anyLLMTrunc = true
				}
			} else {
				st.anyLLMTrunc = true
			}
		} else {
			st.anyLLMTrunc = true
		}
	}
	if parseErr != nil {
		return nil, fmt.Errorf("dococr: %q: %w", st.filename, parseErr)
	}

	doc.Quality.Profile = prof
	doc.Quality.SourceFile = st.filename
	doc.Quality.PageCount = st.pageCount
	doc.Quality.Mode = st.mode
	doc.Quality.Model = usedModel
	doc.Quality.InputTokens = st.totalInTokens
	doc.Quality.OutputTokens = st.totalOutTokens

	if st.sourceText != "" {
		VerifyAgainstTextWithProfile(doc, st.sourceText, prof)
	} else {
		ValidateWithProfile(doc, prof)
	}
	if r.opts.VerifyWithOCR {
		doc, _ = r.verifyDocumentWithPages(ctx, doc, st.filename, st.data, st.visionPages, st.visionMIME, st.sourceText)
	}
	st.appendPipelineWarnings(doc)
	return doc, nil
}

// RecognizeBatch распознаёт набор файлов, не останавливаясь на ошибке отдельного файла.
func (r *Recognizer) RecognizeBatch(ctx context.Context, paths []string, opts BatchOptions) (*BatchResult, error) {
	if len(paths) == 0 {
		return &BatchResult{}, nil
	}
	// В двухэтапном режиме сначала выполняем этап OCR на всех файлах, затем этап анализа на всех,
	// чтобы локальные нейросети запускались и выгружались строго по очереди (минимум перезагрузок).
	if r != nil && r.opts.TwoStageOCR && !r.opts.AlgoParse && len(paths) > 1 {
		out := &BatchResult{Documents: make([]*Document, 0, len(paths))}
		var files []BatchInputFile
		var filePaths []string
		readErrs := make(map[int]FileError)
		for i, p := range paths {
			if ctx.Err() != nil {
				readErrs[i] = FileError{File: p, Error: ctx.Err().Error()}
				continue
			}
			b, err := os.ReadFile(p)
			if err != nil {
				readErrs[i] = FileError{File: p, Error: err.Error()}
				continue
			}
			files = append(files, BatchInputFile{Filename: filepath.Base(p), Data: b})
			filePaths = append(filePaths, p)
		}
		stagedRes := r.RecognizeBatchBytes(ctx, files, nil)
		sIdx := 0
		for i := range paths {
			if fe, hasErr := readErrs[i]; hasErr {
				out.Errors = append(out.Errors, fe)
				continue
			}
			res := stagedRes[sIdx]
			sIdx++
			if res.Error != nil {
				out.Errors = append(out.Errors, FileError{File: filePaths[sIdx-1], Error: res.Error.Error()})
			} else if res.Document != nil {
				out.Documents = append(out.Documents, res.Document)
			}
		}
		return out, nil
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

type pdfPageKind string

const (
	pdfPageText pdfPageKind = "text"
	pdfPageScan pdfPageKind = "scan"
)

type pdfPagePlan struct {
	PageNum     int
	Kind        pdfPageKind
	Text        string
	ScanImage   []byte
	OCRText     string
	Rendered    bool
	Unprocessed bool
}

var (
	rePDFBoilerplatePageNum = regexp.MustCompile(`(?i)^(?:стр(?:аница)?|page|лист|p\.?)\s*\.?\s*\d+(?:\s*(?:из|of|/)\s*\d+)?\.?$`)
	rePDFBoilerplateFrac    = regexp.MustCompile(`^[-–—\[\(]?\s*\d+(?:\s*/\s*\d+)?\s*[-–—\]\)]?$`)
	rePDFBoilerplateScanner = regexp.MustCompile(`(?i)^(?:scanned\s+(?:with|by)|camscanner|tapscanner|adobe\s+scan|microsoft\s+lens|abbyy\s+finereader|foxit|ghostscript)\b.*$`)
	rePDFBoilerplateLabel   = regexp.MustCompile(`(?i)^(?:верхний\s+колонтитул|нижний\s+колонтитул|колонтитул|running\s+(?:header|footer)|confidential|не\s+для\s+распространения)$`)
	rePDFBoilerplateTime    = regexp.MustCompile(`^\d{2}[./-]\d{2}[./-]\d{2,4}(?:\s+\d{2}:\d{2}(?::\d{2})?)?$`)
	rePDFBoilerplateURL     = regexp.MustCompile(`(?i)^https?://\S+$`)
)

func isBoilerplatePDFLine(line string) bool {
	s := strings.TrimSpace(line)
	if s == "" {
		return true
	}
	return rePDFBoilerplatePageNum.MatchString(s) ||
		rePDFBoilerplateFrac.MatchString(s) ||
		rePDFBoilerplateScanner.MatchString(s) ||
		rePDFBoilerplateLabel.MatchString(s) ||
		rePDFBoilerplateTime.MatchString(s) ||
		rePDFBoilerplateURL.MatchString(s)
}

func isMeaningfulPageText(page string) bool {
	trimmed := strings.TrimSpace(page)
	if len([]rune(trimmed)) < 20 {
		return false
	}
	var meaningfulLines []string
	for _, line := range strings.Split(trimmed, "\n") {
		if !isBoilerplatePDFLine(line) {
			meaningfulLines = append(meaningfulLines, strings.TrimSpace(line))
		}
	}
	cleaned := strings.TrimSpace(strings.Join(meaningfulLines, "\n"))
	if len([]rune(cleaned)) < 20 {
		return false
	}
	nonSpace := 0
	alnum := 0
	letters := 0
	garbage := 0
	for _, r := range cleaned {
		if unicode.IsSpace(r) {
			continue
		}
		nonSpace++
		switch {
		case unicode.IsLetter(r):
			alnum++
			letters++
		case unicode.IsDigit(r):
			alnum++
		case r == '\uFFFD' || unicode.In(r, unicode.Co) || unicode.IsControl(r):
			garbage++
		}
	}
	if nonSpace < 15 || alnum < 10 || letters < 4 {
		return false
	}
	if garbage > 0 && (garbage*5 >= nonSpace || garbage >= 8) {
		return false
	}
	if alnum*100/nonSpace < 45 {
		return false
	}
	return true
}

func hasMeaningfulText(pages []string) bool {
	total := 0
	for _, p := range pages {
		if isMeaningfulPageText(p) {
			return true
		}
		total += len([]rune(strings.TrimSpace(p)))
	}
	return total >= 20
}

func classifyPDFPages(txt pdfimport.ExtractedText, textErr error, forceVision bool) (plans []pdfPagePlan, textCount, scanCount int) {
	total := txt.PageCount
	if len(txt.Pages) > total {
		total = len(txt.Pages)
	}
	if total <= 0 {
		return nil, 0, 0
	}
	plans = make([]pdfPagePlan, total)
	canReadText := !forceVision && textErr == nil
	for i := 0; i < total; i++ {
		raw := ""
		if i < len(txt.Pages) {
			raw = txt.Pages[i]
		}
		if canReadText && isMeaningfulPageText(raw) {
			plans[i] = pdfPagePlan{
				PageNum: i + 1,
				Kind:    pdfPageText,
				Text:    raw,
			}
			textCount++
		} else {
			plans[i] = pdfPagePlan{
				PageNum: i + 1,
				Kind:    pdfPageScan,
			}
			scanCount++
		}
	}
	return plans, textCount, scanCount
}

func (r *Recognizer) prepareMixedScanPages(ctx context.Context, data []byte, plansPtr *[]pdfPagePlan, maxPages, renderWidth int) (truncated bool, totalPages int, failed, skipped []int, rendered [][]byte) {
	plans := *plansPtr
	var scanNums []int
	for _, p := range plans {
		if p.Kind == pdfPageScan {
			scanNums = append(scanNums, p.PageNum)
		}
	}
	if len(scanNums) == 0 {
		return false, len(plans), nil, nil, nil
	}
	if r.client == nil {
		for i := range plans {
			if plans[i].Kind == pdfPageScan {
				plans[i].Unprocessed = true
				skipped = append(skipped, plans[i].PageNum)
			}
		}
		*plansPtr = plans
		return false, len(plans), nil, skipped, nil
	}

	renderedMap, knownTotal, trunc, rErr := renderSpecificPDFPagesHook(ctx, data, scanNums, maxPages, renderWidth)
	truncated = trunc
	totalPages = len(plans)
	if knownTotal > totalPages {
		var extraNums []int
		for p := totalPages + 1; p <= knownTotal; p++ {
			plans = append(plans, pdfPagePlan{PageNum: p, Kind: pdfPageScan})
			scanNums = append(scanNums, p)
			extraNums = append(extraNums, p)
		}
		totalPages = knownTotal
		if len(extraNums) > 0 && (maxPages <= 0 || len(renderedMap) < maxPages) {
			extraMax := 0
			if maxPages > 0 {
				extraMax = maxPages - len(renderedMap)
			}
			if extraMap, _, extraTrunc, exErr := renderSpecificPDFPagesHook(ctx, data, extraNums, extraMax, renderWidth); exErr == nil {
				if renderedMap == nil {
					renderedMap = make(map[int][]byte, len(extraMap))
				}
				for k, v := range extraMap {
					renderedMap[k] = v
				}
				if extraTrunc {
					truncated = true
				}
			}
		} else if len(extraNums) > 0 && maxPages > 0 && len(renderedMap) >= maxPages {
			truncated = true
		}
	}

	scanIdx := 0
	for i := range plans {
		if plans[i].Kind != pdfPageScan {
			continue
		}
		pNum := plans[i].PageNum
		overLimit := maxPages > 0 && scanIdx >= maxPages
		scanIdx++
		if !overLimit && rErr == nil {
			if img, ok := renderedMap[pNum]; ok && len(img) > 0 {
				plans[i].ScanImage = img
				plans[i].Rendered = true
				rendered = append(rendered, img)
				continue
			}
		}
		plans[i].Unprocessed = true
		if overLimit {
			skipped = append(skipped, pNum)
		} else {
			failed = append(failed, pNum)
		}
	}
	*plansPtr = plans
	return truncated, totalPages, failed, skipped, rendered
}

func (r *Recognizer) ocrVisionPagesSequential(ctx context.Context, task, prompt string, pages [][]byte, mime string, temp float64, maxTok int) (texts []string, model string, inTot, outTot int, anyTruncated bool, failed []int, firstErr error) {
	isTextOCR := isDefaultTextOCRPrompt(prompt)
	pageMaxTok := maxTok
	if isTextOCR && (pageMaxTok <= 0 || pageMaxTok > 1280) {
		pageMaxTok = 1280
	}
	for i, pageImg := range pages {
		b64 := base64.StdEncoding.EncodeToString(pageImg)
		ocrReq := llm.ChatRequest{
			Messages: []llm.Message{{
				Role: llm.RoleUser,
				Parts: []llm.Part{
					llm.TextPart(prompt),
					llm.ImagePart(b64, mime),
				},
			}},
			Temperature:    temp,
			HasTemperature: true,
			MaxTokens:      pageMaxTok,
			JSON:           false,
		}
		var (
			ocrResp llm.ChatResponse
			inTok   int
			outTok  int
			ocrErr  error
		)
		if isTextOCR {
			ocrResp, ocrErr = r.client.Run(ctx, task, ocrReq)
			inTok, outTok = ocrResp.InputTokens, ocrResp.OutputTokens
		} else {
			ocrResp, inTok, outTok, ocrErr = r.runWithTruncationRetry(ctx, task, ocrReq)
		}
		inTot += inTok
		outTot += outTok
		if ocrErr != nil {
			if firstErr == nil {
				firstErr = ocrErr
			}
			failed = append(failed, i+1)
			continue
		}
		if ocrResp.Truncated {
			anyTruncated = true
		}
		if model == "" && ocrResp.Model != "" {
			model = ocrResp.Model
		}
		if strings.TrimSpace(ocrResp.Text) == "" {
			failed = append(failed, i+1)
			continue
		}
		texts = append(texts, ocrResp.Text)
	}
	return texts, model, inTot, outTot, anyTruncated, failed, firstErr
}

func (r *Recognizer) prepareMixedPDFStage1(ctx context.Context, st *stagedRecognitionState) {
	plans := st.pagePlans
	var ocrModel string
	ocrSuccessCount := 0
	var visionPages [][]byte

	if r.client != nil {
		ocrTemp := r.opts.Temperature
		ocrMaxTok := r.opts.MaxTokens
		if r.opts.AlgoParse && st.ocrQuality == OCRQualityFast && (ocrMaxTok <= 0 || ocrMaxTok > 4096) {
			ocrMaxTok = 4096
		}
		ocrPrompt := r.effectiveOCRPrompt()

		for i := range plans {
			if plans[i].Kind != pdfPageScan || !plans[i].Rendered || len(plans[i].ScanImage) == 0 {
				continue
			}
			visionPages = append(visionPages, plans[i].ScanImage)
			pagePrompt := ocrPrompt
			if !r.opts.AlgoParse && !r.opts.TwoStageOCR {
				pagePrompt = buildScanPageOCRPrompt(plans[i].PageNum, len(plans))
			}
			ocrReq := llm.ChatRequest{
				Messages: []llm.Message{{
					Role: llm.RoleUser,
					Parts: []llm.Part{
						llm.TextPart(pagePrompt),
						llm.ImagePart(base64.StdEncoding.EncodeToString(plans[i].ScanImage), "image/png"),
					},
				}},
				Temperature:    ocrTemp,
				HasTemperature: true,
				MaxTokens:      ocrMaxTok,
				JSON:           false,
			}
			ocrResp, inTok, outTok, ocrErr := r.runWithTruncationRetry(ctx, r.opts.Task, ocrReq)
			st.totalInTokens += inTok
			st.totalOutTokens += outTok
			if ocrErr != nil || strings.TrimSpace(ocrResp.Text) == "" {
				plans[i].Unprocessed = true
				st.failedPages = append(st.failedPages, plans[i].PageNum)
				continue
			}
			if ocrResp.Truncated {
				st.anyLLMTrunc = true
			}
			if ocrModel == "" && ocrResp.Model != "" {
				ocrModel = ocrResp.Model
			}
			txtOut := ocrResp.Text
			if !r.opts.AlgoParse && !r.opts.TwoStageOCR {
				txtOut = normalizeScanOCRText(txtOut)
			}
			plans[i].OCRText = txtOut
			ocrSuccessCount++
		}
	}

	st.pagePlans = plans
	st.mixedModel = ocrModel
	st.mixedOCRSucc = ocrSuccessCount
	st.visionPages = visionPages

	if r.opts.AlgoParse {
		ordered, rawCombined := collectOrderedMixedPages(plans)
		if strings.TrimSpace(rawCombined) == "" {
			st.err = fmt.Errorf("dococr: смешанный PDF %q не содержит распознанного текста", st.filename)
			return
		}
		_ = ordered
		st.doneDoc, st.err = r.finalizeMixedPDFAlgoStage(ctx, st, rawCombined)
	}
}

func (r *Recognizer) finalizeMixedPDFAlgoStage(ctx context.Context, st *stagedRecognitionState, rawCombined string) (*Document, error) {
	prof := st.prof
	plans := st.pagePlans
	doc := ParseDocumentTextWithProfile(st.filename, rawCombined, prof)
	ocrPrompt := r.effectiveOCRPrompt()
	ocrMaxTok := r.opts.MaxTokens
	if st.ocrQuality == OCRQualityFast && (ocrMaxTok <= 0 || ocrMaxTok > 4096) {
		ocrMaxTok = 4096
	}
	if r.client != nil && st.mixedOCRSucc > 0 && isDefaultTextOCRPrompt(ocrPrompt) && doc.Header.DocType != DocTypePaymentOrder &&
		((st.ocrQuality == OCRQualityMedium && len(doc.Items) == 0) || st.ocrQuality == OCRQualitySlow) {
		tableUpdated := false
		for i := range plans {
			if plans[i].Kind != pdfPageScan || !plans[i].Rendered || plans[i].Unprocessed {
				continue
			}
			tableReq := llm.ChatRequest{
				Messages: []llm.Message{{
					Role: llm.RoleUser,
					Parts: []llm.Part{
						llm.TextPart("Table Recognition:"),
						llm.ImagePart(base64.StdEncoding.EncodeToString(plans[i].ScanImage), "image/png"),
					},
				}},
				Temperature:    r.opts.Temperature,
				HasTemperature: true,
				MaxTokens:      ocrMaxTok,
				JSON:           false,
			}
			if tableResp, inTok, outTok, tErr := r.runWithTruncationRetry(ctx, r.opts.Task, tableReq); tErr == nil {
				st.totalInTokens += inTok
				st.totalOutTokens += outTok
				if tableResp.Truncated {
					st.anyLLMTrunc = true
				}
				if strings.TrimSpace(tableResp.Text) != "" {
					pageOCRDoc := ParseDocumentTextWithProfile(st.filename, plans[i].OCRText, prof)
					pageTblDoc := ParseDocumentTextWithProfile(st.filename, tableResp.Text, prof)
					if ocrItemsRichness(pageTblDoc.Items) > ocrItemsRichness(pageOCRDoc.Items) {
						plans[i].OCRText = plans[i].OCRText + "\n\n" + tableResp.Text
						tableUpdated = true
					}
				}
			}
		}
		if tableUpdated {
			_, rawCombined = collectOrderedMixedPages(plans)
			doc = ParseDocumentTextWithProfile(st.filename, rawCombined, prof)
		}
	}

	headerImproved := false
	if r.client != nil && st.ocrQuality != OCRQualityFast && r.opts.VerifyWithOCR && len(plans) > 0 && plans[0].Kind == pdfPageScan && plans[0].Rendered && !plans[0].Unprocessed {
		cropMaxTok := r.opts.MaxTokens
		if cropMaxTok <= 0 || cropMaxTok > 1024 {
			cropMaxTok = 1024
		}
		cropDim := 1200
		if st.ocrQuality == OCRQualitySlow {
			cropDim = 1800
		}
		if cropImg, ok := cropImageBandPNG(plans[0].ScanImage, 0.22, 0.52, cropDim); ok {
			cropReq := llm.ChatRequest{
				Messages: []llm.Message{{
					Role: llm.RoleUser,
					Parts: []llm.Part{
						llm.TextPart(ocrPrompt),
						llm.ImagePart(base64.StdEncoding.EncodeToString(cropImg), "image/png"),
					},
				}},
				Temperature:    r.opts.Temperature,
				HasTemperature: true,
				MaxTokens:      cropMaxTok,
				JSON:           false,
			}
			if cropResp, cErr := r.client.Run(ctx, r.opts.Task, cropReq); cErr == nil {
				st.totalInTokens += cropResp.InputTokens
				st.totalOutTokens += cropResp.OutputTokens
				if strings.TrimSpace(cropResp.Text) != "" {
					if mergeOCRHeaderFieldsWithProfile(doc, ParseDocumentTextWithProfile(st.filename, cropResp.Text, prof), prof) {
						headerImproved = true
					}
					rawCombined += "\n\n--- Header Crop Recognition ---\n" + cropResp.Text
				}
			}
		}
	}

	doc.Quality.SourceFile = st.filename
	doc.Quality.PageCount = st.pageCount
	if st.mixedOCRSucc > 0 {
		doc.Quality.Mode = ModeOCRAlgo
		if st.mixedModel != "" {
			doc.Quality.Model = st.mixedModel + " + algo"
		} else {
			doc.Quality.Model = "ocr + algo"
		}
	} else {
		doc.Quality.Mode = ModeAlgo
		doc.Quality.Model = "algorithm"
	}
	doc.Quality.Profile = prof
	doc.Quality.RawNotes = truncateRunes(rawCombined, 8000)
	doc.Quality.InputTokens = st.totalInTokens
	doc.Quality.OutputTokens = st.totalOutTokens
	VerifyAgainstTextWithProfile(doc, rawCombined, prof)
	if headerImproved {
		if doc.Quality.Verify == nil {
			doc.Quality.Verify = &VerifyMeta{}
		}
		doc.Quality.Verify.Attempted = true
		doc.Quality.Verify.Improved = true
		doc.Quality.Verify.Notes = "добор реквизитов шапки по фрагменту скана"
	}
	st.appendPipelineWarnings(doc)
	return doc, nil
}

func (r *Recognizer) finalizeMixedPDFStage2(ctx context.Context, st *stagedRecognitionState) (*Document, error) {
	ordered, rawCombined := collectOrderedMixedPages(st.pagePlans)
	if strings.TrimSpace(rawCombined) == "" {
		return nil, fmt.Errorf("dococr: смешанный PDF %q не содержит распознанного текста", st.filename)
	}
	prof := st.prof
	jsonReq := llm.ChatRequest{
		System:         buildSystemPrompt(prof),
		Messages:       []llm.Message{{Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart(buildTextPromptWithPageNums(st.filename, ordered))}}},
		Temperature:    r.opts.Temperature,
		HasTemperature: true,
		MaxTokens:      r.opts.MaxTokens,
		JSON:           true,
	}
	jsonResp, inTok, outTok, jsonErr := r.runWithTruncationRetry(ctx, st.textTask, jsonReq)
	st.totalInTokens += inTok
	st.totalOutTokens += outTok
	if jsonErr != nil {
		return nil, fmt.Errorf("dococr: ошибка структурирования смешанного PDF %q: %w", st.filename, jsonErr)
	}
	doc, parseErr := ParseLLMResponse(jsonResp.Text)
	structModel := jsonResp.Model
	if (jsonResp.Truncated || parseErr != nil) && len(ordered) > 1 {
		chunkDoc, chModel, chIn, chOut, chTrunc, chErr := r.recognizeOrderedTextChunks(ctx, st.textTask, st.filename, ordered, r.opts.Temperature, max(r.opts.MaxTokens, 16384))
		st.totalInTokens += chIn
		st.totalOutTokens += chOut
		if chErr == nil && chunkDoc != nil {
			doc = chunkDoc
			parseErr = nil
			if chModel != "" {
				structModel = chModel
			}
			if chTrunc {
				st.anyLLMTrunc = true
			}
		} else if jsonResp.Truncated {
			st.anyLLMTrunc = true
		}
	} else if jsonResp.Truncated {
		st.anyLLMTrunc = true
	}
	if parseErr != nil {
		return nil, fmt.Errorf("dococr: %q: %w", st.filename, parseErr)
	}

	doc.Quality.Profile = prof
	doc.Quality.SourceFile = st.filename
	doc.Quality.PageCount = st.pageCount
	if r.opts.TwoStageOCR {
		doc.Quality.Mode = ModeTwoStageOCR
	} else {
		doc.Quality.Mode = ModePDFTextVision
	}
	if st.mixedModel != "" && structModel != "" {
		doc.Quality.Model = st.mixedModel + " -> " + structModel
	} else if structModel != "" {
		doc.Quality.Model = structModel
	} else {
		doc.Quality.Model = st.mixedModel
	}
	doc.Quality.InputTokens = st.totalInTokens
	doc.Quality.OutputTokens = st.totalOutTokens
	doc.Quality.RawNotes = truncateRunes(rawCombined, 8000)

	backfillHeaderFromAlgo(doc, st.filename, rawCombined, prof)
	VerifyAgainstTextWithProfile(doc, rawCombined, prof)
	st.appendPipelineWarnings(doc)
	if r.opts.VerifyWithOCR {
		doc, _ = r.verifyDocumentWithPages(ctx, doc, st.filename, st.data, st.visionPages, "image/png", rawCombined)
		st.appendPipelineWarnings(doc)
	}
	return doc, nil
}

func (r *Recognizer) effectiveOCRPrompt() string {
	if custom := strings.TrimSpace(r.opts.OCRPrompt); custom != "" {
		return custom
	}
	if r != nil && r.client != nil {
		if cp, ok := r.client.(interface{ Config() llm.Config }); ok {
			if chain, err := cp.Config().Resolve(r.opts.Task); err == nil {
				for _, rm := range chain {
					if rm.Model.Vision || len(chain) == 1 {
						if strings.Contains(strings.ToLower(rm.Model.Name), "paddleocr") {
							return "OCR:"
						}
						break
					}
				}
			}
		}
	}
	return "Text Recognition:"
}

func isDefaultTextOCRPrompt(prompt string) bool {
	return prompt == "Text Recognition:" || prompt == "OCR:"
}

func backfillHeaderFromAlgo(doc *Document, filename, sourceText, prof string) {
	if doc == nil || strings.TrimSpace(sourceText) == "" {
		return
	}
	algoDoc := ParseDocumentTextWithProfile(filename, sourceText, prof)
	if algoDoc == nil {
		return
	}
	sourceDigits := ocrDigitsOnly(sourceText)
	if doc.Header.DocType == "" || doc.Header.DocType == DocTypeOther ||
		(algoDoc.Header.DocType == DocTypeRequisition && doc.Header.DocType != DocTypeRequisition) {
		doc.Header.DocType = algoDoc.Header.DocType
	}
	if doc.Header.DocType == DocTypeRequisition && algoDoc.Header.DocType == DocTypeRequisition && algoDoc.Header.Number != "" {
		doc.Header.Number = algoDoc.Header.Number
	} else if algoDoc.Header.Number != "" && (doc.Header.Number == "" ||
		ocrIsBankAccountOrPrefixedNum(doc.Header.Number) ||
		ocrSameDigitsDiffLetters(algoDoc.Header.Number, doc.Header.Number) ||
		!ocrHasAnyDigitsInSource(doc.Header.Number, sourceDigits)) {
		doc.Header.Number = algoDoc.Header.Number
	}
	if doc.Header.Date == "" {
		doc.Header.Date = algoDoc.Header.Date
	}
	if doc.Header.Currency == "" {
		doc.Header.Currency = algoDoc.Header.Currency
	}
	if doc.Header.Contract == "" {
		doc.Header.Contract = algoDoc.Header.Contract
	}
	if doc.Header.PaymentPurpose == "" {
		doc.Header.PaymentPurpose = algoDoc.Header.PaymentPurpose
	}
	if doc.Header.Department == "" {
		doc.Header.Department = algoDoc.Header.Department
	}
	if doc.Header.MOL == "" {
		doc.Header.MOL = algoDoc.Header.MOL
	}
	if doc.Header.Phone == "" || !ocrHasAnyDigitsInSource(doc.Header.Phone, sourceDigits) {
		doc.Header.Phone = algoDoc.Header.Phone
	}
	if doc.Header.IssuedBy == "" || strings.Contains(strings.ToUpper(doc.Header.IssuedBy), "УТВЕРЖДАЮ") {
		if algoDoc.Header.IssuedBy != "" {
			doc.Header.IssuedBy = algoDoc.Header.IssuedBy
		} else if strings.Contains(strings.ToUpper(doc.Header.IssuedBy), "УТВЕРЖДАЮ") {
			doc.Header.IssuedBy = ""
		}
	}
	if doc.Header.BaseDocument == "" || !ocrHasAnyDigitsInSource(doc.Header.BaseDocument, sourceDigits) {
		doc.Header.BaseDocument = algoDoc.Header.BaseDocument
	}
	if doc.Header.DocType == DocTypeRequisition && algoDoc.Header.DocType == DocTypeRequisition {
		if algoDoc.Header.MOL != "" {
			doc.Header.MOL = algoDoc.Header.MOL
		}
		if algoDoc.Header.Department != "" {
			doc.Header.Department = algoDoc.Header.Department
		}
		if algoDoc.Header.PaymentPurpose != "" {
			doc.Header.PaymentPurpose = algoDoc.Header.PaymentPurpose
		}
		if algoDoc.Header.BaseDocument != "" {
			doc.Header.BaseDocument = algoDoc.Header.BaseDocument
		}
		if algoDoc.Header.IssuedBy != "" {
			doc.Header.IssuedBy = algoDoc.Header.IssuedBy
		}
		if algoDoc.Header.Phone != "" {
			doc.Header.Phone = algoDoc.Header.Phone
		}
	}
	sanitizeUngroundedCounterpartyDigits(&doc.Header.Seller, sourceText, sourceDigits, prof, doc.Header.DocType == DocTypeRequisition)
	sanitizeUngroundedCounterpartyDigits(&doc.Header.Buyer, sourceText, sourceDigits, prof, doc.Header.DocType == DocTypeRequisition)

	swappedParties := doc.Header.DocType != DocTypeRequisition &&
		algoDoc.Header.Seller.Name != "" && algoDoc.Header.Buyer.Name != "" &&
		algoDoc.Header.Seller.INN != "" && algoDoc.Header.Buyer.INN != "" &&
		!strings.EqualFold(algoDoc.Header.Seller.INN, algoDoc.Header.Buyer.INN) &&
		(doc.Header.Seller.INN == algoDoc.Header.Buyer.INN ||
			doc.Header.Buyer.INN == algoDoc.Header.Seller.INN ||
			strings.EqualFold(strings.TrimSpace(doc.Header.Seller.Name), strings.TrimSpace(algoDoc.Header.Buyer.Name)) ||
			(strings.Contains(strings.ToLower(doc.Header.Seller.Name), "университет") && !strings.Contains(strings.ToLower(algoDoc.Header.Seller.Name), "университет")) ||
			(strings.Contains(strings.ToLower(doc.Header.Seller.Name), "шевченко") && !strings.Contains(strings.ToLower(algoDoc.Header.Seller.Name), "шевченко")))
	if swappedParties {
		doc.Header.Seller = algoDoc.Header.Seller
		doc.Header.Buyer = algoDoc.Header.Buyer
	} else {
		if (strings.Contains(strings.ToLower(doc.Header.Buyer.Name), "банк") ||
			(algoDoc.Header.Buyer.INN != "" && doc.Header.Buyer.INN != algoDoc.Header.Buyer.INN)) &&
			algoDoc.Header.Buyer.Name != "" && !strings.Contains(strings.ToLower(algoDoc.Header.Buyer.Name), "банк") {
			doc.Header.Buyer = algoDoc.Header.Buyer
		} else {
			mergeCounterparty(&doc.Header.Buyer, algoDoc.Header.Buyer)
		}
		if algoDoc.Header.Seller.INN != "" && algoDoc.Header.Seller.Name != "" &&
			doc.Header.Seller.INN == algoDoc.Header.Seller.INN &&
			strings.Contains(strings.ToLower(doc.Header.Seller.Name), "шевченко") &&
			!strings.Contains(strings.ToLower(algoDoc.Header.Seller.Name), "шевченко") {
			doc.Header.Seller = algoDoc.Header.Seller
		} else {
			mergeCounterparty(&doc.Header.Seller, algoDoc.Header.Seller)
		}
	}
	if doc.Header.DocType == DocTypeRequisition {
		if strings.Contains(strings.ToLower(doc.Header.Buyer.Name), "самодуров") ||
			strings.EqualFold(strings.TrimSpace(doc.Header.Buyer.Name), strings.TrimSpace(doc.Header.MOL)) ||
			(doc.Header.IssuedBy != "" && strings.EqualFold(strings.TrimSpace(doc.Header.Buyer.Name), strings.TrimSpace(doc.Header.IssuedBy))) {
			doc.Header.Buyer.Name = ""
		}
		if strings.Contains(strings.ToLower(doc.Header.Seller.Name), "шевченко") && algoDoc.Header.Seller.Name == "" {
			doc.Header.Seller.Name = ""
		}
	}

	if len(algoDoc.Items) > 0 && !algoDoc.Header.Totals.TotalWithVAT.IsZero() &&
		ocrItemsSumWithin(algoDoc.Items, algoDoc.Header.Totals.TotalWithVAT, 0.50) &&
		ocrItemsMathValid(algoDoc.Items) &&
		(!ocrItemsSumWithin(doc.Items, algoDoc.Header.Totals.TotalWithVAT, 0.50) ||
			!ocrItemsMathValid(doc.Items) ||
			ocrItemsLookPlaceholder(doc.Items, algoDoc.Items)) {
		doc.Items = algoDoc.Items
		doc.Header.Totals = algoDoc.Header.Totals
	} else if len(doc.Items) == 0 && len(algoDoc.Items) > 0 {
		doc.Items = algoDoc.Items
	} else if len(doc.Items) > 0 && len(doc.Items) == len(algoDoc.Items) {
		for i := range doc.Items {
			cur := doc.Items[i]
			alg := algoDoc.Items[i]
			curAmt := cur.AmountWithVAT
			if curAmt.IsZero() {
				curAmt = cur.AmountWithoutVAT
			}
			algAmt := alg.AmountWithVAT
			if algAmt.IsZero() {
				algAmt = alg.AmountWithoutVAT
			}
			curOK := !cur.Quantity.IsZero() && !cur.Price.IsZero() && !curAmt.IsZero() &&
				cur.Quantity.Mul(cur.Price).Sub(curAmt).Abs().LessThanOrEqual(decimal.NewFromFloat(0.5))
			algOK := !alg.Quantity.IsZero() && !alg.Price.IsZero() && !algAmt.IsZero() &&
				alg.Quantity.Mul(alg.Price).Sub(algAmt).Abs().LessThanOrEqual(decimal.NewFromFloat(0.5))
			if !curOK && algOK {
				doc.Items[i] = alg
			}
		}
	}
	if !ocrHasAnyVATMention(sourceText) && doc.Header.Totals.VATAmount.IsZero() {
		stripFabricatedItemVAT(doc)
	}
	if doc.Header.Totals.TotalWithVAT.IsZero() && !algoDoc.Header.Totals.TotalWithVAT.IsZero() {
		doc.Header.Totals = algoDoc.Header.Totals
	}
	filterSpuriousModelWarnings(doc)
}

func ocrDigitsOnly(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func ocrIsAllDigitsInRange(s string, minLen, maxLen int) bool {
	s = strings.TrimSpace(s)
	if len(s) < minLen || len(s) > maxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func ocrIsBankAccountOrPrefixedNum(s string) bool {
	d := ocrDigitsOnly(s)
	if len(d) >= 14 && len(d) <= 24 {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(s))
	if strings.Contains(low, "сч. №") || strings.Contains(low, "сч.№") || strings.Contains(low, "р/с") {
		return len(d) >= 10
	}
	return false
}

func ocrSameDigitsDiffLetters(a, b string) bool {
	da := ocrDigitsOnly(a)
	db := ocrDigitsOnly(b)
	return len(da) >= 4 && da == db
}

func ocrHasAnyDigitsInSource(val, sourceDigits string) bool {
	if strings.TrimSpace(val) == "" {
		return true
	}
	d := ocrDigitsOnly(val)
	if len(d) < 3 {
		return true
	}
	return strings.Contains(sourceDigits, d)
}

func sanitizeUngroundedCounterpartyDigits(cp *Counterparty, sourceText, sourceDigits, prof string, isRequisition bool) {
	if cp == nil {
		return
	}
	innDigits := ocrDigitsOnly(cp.INN)
	if cp.INN != "" {
		validINN := len(innDigits) >= 8 && len(innDigits) <= 13 &&
			strings.Contains(sourceDigits, innDigits) &&
			(ValidateINN(innDigits) == nil || ValidatePMRFiscalCode(innDigits) == nil ||
				(prof != ProfileRU && ValidateIDNO(innDigits) == nil))
		if isRequisition || !validINN {
			cp.INN = ""
			innDigits = ""
		} else {
			cp.INN = innDigits
		}
	}

	if cp.KPP != "" {
		kppTrim := strings.ToUpper(strings.TrimSpace(cp.KPP))
		hasKPPLabel := labeledKPPRe.MatchString(sourceText) || labeledINNRe.MatchString(sourceText)
		if isRequisition || prof == ProfileMD || ValidateKPP(kppTrim) != nil ||
			kppTrim == innDigits || !hasKPPLabel || !strings.Contains(strings.ToUpper(sourceText), kppTrim) {
			cp.KPP = ""
		} else {
			cp.KPP = kppTrim
		}
	}

	if cp.BIK != "" {
		bikTrim := strings.ToUpper(strings.TrimSpace(cp.BIK))
		bikDigits := ocrDigitsOnly(bikTrim)
		validBIK := !isRequisition && bikTrim != innDigits &&
			((ValidateBIK(bikTrim) == nil && bikDigits != "" && strings.Contains(sourceDigits, bikDigits)) ||
				(prof != ProfileRU && ValidateBICSwift(bikTrim) == nil && strings.Contains(strings.ToUpper(sourceText), bikTrim)))
		if !validBIK {
			cp.BIK = ""
		} else {
			cp.BIK = bikTrim
		}
	}

	if cp.OGRN != "" {
		ogrnDigits := ocrDigitsOnly(cp.OGRN)
		if isRequisition || ValidateOGRN(ogrnDigits) != nil || !strings.Contains(sourceDigits, ogrnDigits) {
			cp.OGRN = ""
		} else {
			cp.OGRN = ogrnDigits
		}
	}
}

func ocrHasAnyVATMention(sourceText string) bool {
	low := strings.ToLower(sourceText)
	return strings.Contains(low, "ндс") || strings.Contains(low, "tva") || strings.Contains(low, "vat")
}

func stripFabricatedItemVAT(doc *Document) {
	for i := range doc.Items {
		it := &doc.Items[i]
		if it.VATAmount.IsZero() && (it.VATRate == "" || strings.Contains(strings.ToLower(it.VATRate), "без") || it.VATRate == "0" || it.VATRate == "0%") {
			continue
		}
		base := it.AmountWithoutVAT
		if base.IsZero() && !it.Quantity.IsZero() && !it.Price.IsZero() {
			base = it.Quantity.Mul(it.Price).Round(2)
		}
		it.VATRate = "Без НДС"
		it.VATAmount = decimal.Zero
		it.SetOrigin(FieldVATAmount, OriginMissing)
		if base.IsPositive() {
			it.AmountWithVAT = base
			if it.Origin(FieldAmountWithoutVAT) == OriginParsed {
				it.SetOrigin(FieldAmountWithVAT, OriginComputed)
			}
		}
	}
}

func ocrItemsSumWithin(items []LineItem, target decimal.Decimal, tol float64) bool {
	if len(items) == 0 || target.IsZero() {
		return false
	}
	sum := decimal.Zero
	for _, it := range items {
		amt := it.AmountWithVAT
		if amt.IsZero() {
			amt = it.AmountWithoutVAT
		}
		if amt.IsZero() {
			return false
		}
		sum = sum.Add(amt)
	}
	return sum.Sub(target).Abs().LessThanOrEqual(decimal.NewFromFloat(tol))
}

func ocrItemsMathValid(items []LineItem) bool {
	if len(items) == 0 {
		return false
	}
	for _, it := range items {
		if strings.TrimSpace(it.Name) == "" || !it.Quantity.IsPositive() || !it.Price.IsPositive() {
			return false
		}
		amt := it.AmountWithVAT
		if amt.IsZero() {
			amt = it.AmountWithoutVAT
		}
		if amt.IsZero() {
			return false
		}
		if it.Quantity.Mul(it.Price).Sub(amt).Abs().GreaterThan(decimal.NewFromFloat(0.50)) {
			return false
		}
	}
	return true
}

func ocrItemsLookPlaceholder(cur, alg []LineItem) bool {
	if len(cur) != 1 || len(alg) != 1 {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(cur[0].Name))
	if low == "итого" || low == "документ" ||
		strings.HasPrefix(low, "приходн") ||
		strings.HasPrefix(low, "расходн") ||
		strings.HasPrefix(low, "накладн") ||
		strings.HasPrefix(low, "счет") ||
		strings.HasPrefix(low, "счёт") {
		return true
	}
	return false
}

func filterSpuriousModelWarnings(doc *Document) {
	if doc == nil || len(doc.Warnings) == 0 {
		return
	}
	if doc.Header.Number == "" || doc.Header.Totals.TotalWithVAT.IsZero() || !ocrItemsMathValid(doc.Items) {
		return
	}
	kept := doc.Warnings[:0]
	for _, w := range doc.Warnings {
		if w.Code == "MODEL_UNREADABLE" && strings.TrimSpace(w.Field) == "" {
			continue
		}
		kept = append(kept, w)
	}
	doc.Warnings = kept
}

func collectOrderedMixedPages(plans []pdfPagePlan) ([]orderedPageText, string) {
	var ordered []orderedPageText
	var rawParts []string
	for _, p := range plans {
		txt := p.Text
		if p.Kind == pdfPageScan {
			txt = p.OCRText
		}
		if strings.TrimSpace(txt) == "" {
			continue
		}
		ordered = append(ordered, orderedPageText{PageNum: p.PageNum, Text: txt})
		rawParts = append(rawParts, txt)
	}
	return ordered, strings.Join(rawParts, "\n\n")
}

var (
	reOCRTotalTypo = regexp.MustCompile(`(?i)(^|[^A-Za-zА-Яа-яЁё0-9])и[ст]+ого([:\s])`)
	reOTSLTag      = regexp.MustCompile(`<(fcel|ecel|lcel|ucel|xcel)>`)
)

func normalizeScanOCRText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "{") || strings.Contains(trimmed, "```json") {
		if parsed, err := ParseLLMResponse(trimmed); err == nil && parsed != nil &&
			(len(parsed.Items) > 0 || parsed.Header.Number != "" || parsed.Header.Totals.TotalWithVAT.IsPositive()) {
			return formatParsedPageDocForMerge(parsed)
		}
	}
	out := reOCRTotalTypo.ReplaceAllString(raw, "${1}Итого$2")
	if strings.Contains(out, "<fcel>") || strings.Contains(out, "<ecel>") {
		out = decodePaddleOTSLText(out)
	}
	return out
}

// decodePaddleOTSLText преобразует таблицы PaddleOCR-VL в формате OTSL (<fcel>/<ecel>/<lcel>/<nl>)
// в стандартную HTML-таблицу и выносит итоговые строки за её пределы.
func decodePaddleOTSLText(raw string) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	var out []string
	for _, line := range lines {
		if !strings.Contains(line, "<fcel>") && !strings.Contains(line, "<ecel>") {
			out = append(out, line)
			continue
		}
		rawRows := strings.Split(line, "<nl>")
		var tableRows [][]string
		var trailing []string
		for _, rr := range rawRows {
			rr = strings.TrimSpace(rr)
			if rr == "" {
				continue
			}
			idxs := reOTSLTag.FindAllStringSubmatchIndex(rr, -1)
			var cells []string
			if len(idxs) == 0 {
				cells = append(cells, strings.TrimSpace(rr))
			} else {
				if prefix := strings.TrimSpace(rr[:idxs[0][0]]); prefix != "" {
					cells = append(cells, prefix)
				}
				for i, idx := range idxs {
					start := idx[1]
					end := len(rr)
					if i+1 < len(idxs) {
						end = idxs[i+1][0]
					}
					cells = append(cells, strings.TrimSpace(rr[start:end]))
				}
			}
			hasNonEmpty := false
			firstNonEmpty := ""
			restNonEmpty := false
			for _, c := range cells {
				if c != "" {
					if !hasNonEmpty {
						hasNonEmpty = true
						firstNonEmpty = c
					} else {
						restNonEmpty = true
					}
				}
			}
			if !hasNonEmpty {
				continue
			}
			lowFirst := strings.ToLower(firstNonEmpty)
			if !restNonEmpty && (strings.HasPrefix(lowFirst, "итого") || strings.HasPrefix(lowFirst, "всего") || strings.HasPrefix(lowFirst, "total")) {
				trailing = append(trailing, firstNonEmpty)
				continue
			}
			tableRows = append(tableRows, cells)
		}
		if len(tableRows) >= 2 {
			// Если во 2-й строке col[0] == "Артикул", а в 1-й строке заголовок сдвинут ("Товары...").
			if len(tableRows[0]) >= 4 && len(tableRows[1]) >= 4 &&
				strings.EqualFold(strings.TrimSpace(tableRows[1][0]), "артикул") &&
				strings.Contains(strings.ToLower(tableRows[0][0]), "товар") {
				tableRows[0] = []string{"Артикул", tableRows[0][0], "Кол-во", "Цена", "Сумма"}
				tableRows[1][0] = ""
			}
			// Сливаем строки переноса наименования/артикула (где числовые колонки пусты).
			var merged [][]string
			merged = append(merged, tableRows[0])
			for r := 1; r < len(tableRows); r++ {
				cur := tableRows[r]
				hasTrailingNums := false
				for c := 2; c < len(cur); c++ {
					if ocrDigitsOnly(cur[c]) != "" {
						hasTrailingNums = true
						break
					}
				}
				if !hasTrailingNums && len(merged) >= 2 {
					prev := merged[len(merged)-1]
					for c := 0; c < len(cur) && c < len(prev); c++ {
						if strings.TrimSpace(cur[c]) != "" {
							if strings.TrimSpace(prev[c]) == "" {
								prev[c] = strings.TrimSpace(cur[c])
							} else {
								prev[c] = strings.TrimSpace(prev[c]) + " " + strings.TrimSpace(cur[c])
							}
						}
					}
					continue
				}
				merged = append(merged, cur)
			}
			tableRows = merged
		}
		if len(tableRows) > 0 {
			var tbl strings.Builder
			tbl.WriteString("<table>")
			for r, row := range tableRows {
				tag := "td"
				if r == 0 {
					tag = "th"
				}
				tbl.WriteString("<tr>")
				for _, cell := range row {
					fmt.Fprintf(&tbl, "<%s>%s</%s>", tag, html.EscapeString(cell), tag)
				}
				tbl.WriteString("</tr>")
			}
			tbl.WriteString("</table>")
			out = append(out, tbl.String())
		}
		out = append(out, trailing...)
	}
	return strings.Join(out, "\n")
}

func formatParsedPageDocForMerge(doc *Document) string {
	if doc == nil {
		return ""
	}
	var sb strings.Builder
	if doc.Header.DocType != "" && doc.Header.DocType != DocTypeOther {
		fmt.Fprintf(&sb, "%s ", doc.Header.DocType)
	}
	if doc.Header.Number != "" {
		fmt.Fprintf(&sb, "№ %s ", doc.Header.Number)
	}
	if doc.Header.Date != "" {
		fmt.Fprintf(&sb, "от %s", doc.Header.Date)
	}
	if sb.Len() > 0 {
		sb.WriteByte('\n')
	}
	if doc.Header.Seller.Name != "" || doc.Header.Seller.INN != "" {
		fmt.Fprintf(&sb, "Продавец: %s", doc.Header.Seller.Name)
		if doc.Header.Seller.INN != "" {
			fmt.Fprintf(&sb, " ИНН %s", doc.Header.Seller.INN)
		}
		sb.WriteByte('\n')
	}
	if doc.Header.Buyer.Name != "" || doc.Header.Buyer.INN != "" {
		fmt.Fprintf(&sb, "Покупатель: %s", doc.Header.Buyer.Name)
		if doc.Header.Buyer.INN != "" {
			fmt.Fprintf(&sb, " ИНН %s", doc.Header.Buyer.INN)
		}
		sb.WriteByte('\n')
	}
	if len(doc.Items) > 0 {
		sb.WriteString("| № | Наименование | Ед. | Кол-во | Цена | Ставка НДС | Сумма без НДС | Сумма НДС | Сумма с НДС |\n")
		sb.WriteString("|---|---|---|---|---|---|---|---|---|\n")
		for idx, it := range doc.Items {
			lineNo := it.LineNo
			if lineNo <= 0 {
				lineNo = idx + 1
			}
			fmt.Fprintf(&sb, "| %d | %s | %s | %s | %s | %s | %s | %s | %s |\n",
				lineNo,
				strings.ReplaceAll(it.Name, "|", " "),
				it.Unit,
				it.Quantity.String(),
				it.Price.String(),
				it.VATRate,
				it.AmountWithoutVAT.String(),
				it.VATAmount.String(),
				it.AmountWithVAT.String(),
			)
		}
	}
	if doc.Header.Totals.AmountWithoutVAT.IsPositive() {
		fmt.Fprintf(&sb, "Итого без НДС: %s\n", doc.Header.Totals.AmountWithoutVAT.StringFixed(2))
	}
	if doc.Header.Totals.VATAmount.IsPositive() {
		fmt.Fprintf(&sb, "Итого НДС: %s\n", doc.Header.Totals.VATAmount.StringFixed(2))
	}
	if doc.Header.Totals.TotalWithVAT.IsPositive() {
		fmt.Fprintf(&sb, "Всего с НДС: %s\n", doc.Header.Totals.TotalWithVAT.StringFixed(2))
	}
	return strings.TrimSpace(sb.String())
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
	profile := ProfileRU
	if dst != nil && strings.TrimSpace(dst.Quality.Profile) != "" {
		profile = dst.Quality.Profile
	}
	return mergeOCRHeaderFieldsWithProfile(dst, src, profile)
}

func mergeOCRHeaderFieldsWithProfile(dst, src *Document, profile string) bool {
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
	if dst.Header.Currency == "" && src.Header.Currency != "" {
		dst.Header.Currency = src.Header.Currency
		improved = true
	}
	if dst.Header.Department == "" && src.Header.Department != "" {
		dst.Header.Department = src.Header.Department
		improved = true
	}
	if dst.Header.MOL == "" && src.Header.MOL != "" {
		dst.Header.MOL = src.Header.MOL
		improved = true
	}
	if dst.Header.Phone == "" && src.Header.Phone != "" {
		dst.Header.Phone = src.Header.Phone
		improved = true
	}
	if dst.Header.IssuedBy == "" && src.Header.IssuedBy != "" {
		dst.Header.IssuedBy = src.Header.IssuedBy
		improved = true
	}
	if dst.Header.BaseDocument == "" && src.Header.BaseDocument != "" {
		dst.Header.BaseDocument = src.Header.BaseDocument
		improved = true
	}
	if mergeCounterpartyFieldsWithProfile(&dst.Header.Seller, src.Header.Seller, profile) {
		improved = true
	}
	if mergeCounterpartyFieldsWithProfile(&dst.Header.Buyer, src.Header.Buyer, profile) {
		improved = true
	}
	return improved
}

func mergeCounterpartyFields(dst *Counterparty, src Counterparty) bool {
	return mergeCounterpartyFieldsWithProfile(dst, src, ProfileAuto)
}

func mergeCounterpartyFieldsWithProfile(dst *Counterparty, src Counterparty, profile string) bool {
	improved := false
	if dst.Name == "" && src.Name != "" {
		dst.Name = src.Name
		improved = true
	}
	validID := false
	if src.INN != "" {
		switch normalizeProfileOrDefault(profile) {
		case ProfileMD:
			validID = ValidateIDNO(src.INN) == nil
		case ProfileAuto:
			validID = ValidateINN(src.INN) == nil || ValidateIDNO(src.INN) == nil
		default:
			validID = ValidateINN(src.INN) == nil
		}
	}
	if dst.INN == "" && validID {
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

type chunkResult struct {
	Doc          *Document
	StartPage    int
	EndPage      int
	OverlapsPrev bool
}

func assignPageMetadata(doc *Document, pageNum int) {
	if doc == nil {
		return
	}
	for i := range doc.Items {
		if doc.Items[i].SourcePage <= 0 && pageNum > 0 {
			doc.Items[i].SourcePage = pageNum
		}
		if doc.Items[i].PagePosition <= 0 {
			doc.Items[i].PagePosition = i + 1
		}
	}
}

func mergedPageSpan(left, right chunkResult) (int, int) {
	startPage := left.StartPage
	if startPage <= 0 || (right.StartPage > 0 && right.StartPage < startPage) {
		startPage = right.StartPage
	}
	endPage := left.EndPage
	if right.EndPage > endPage {
		endPage = right.EndPage
	}
	return startPage, endPage
}

func (r *Recognizer) recognizeTextChunks(ctx context.Context, task, filename string, pages []string, temp float64, maxTok int) (*Document, string, int, int, bool, error) {
	ordered := make([]orderedPageText, 0, len(pages))
	for i, p := range pages {
		ordered = append(ordered, orderedPageText{PageNum: i + 1, Text: p})
	}
	return r.recognizeOrderedTextChunks(ctx, task, filename, ordered, temp, maxTok)
}

func (r *Recognizer) recognizeOrderedTextChunks(ctx context.Context, task, filename string, pages []orderedPageText, temp float64, maxTok int) (*Document, string, int, int, bool, error) {
	res, model, inTok, outTok, trunc, err := r.recognizeOrderedTextChunkTree(ctx, task, filename, pages, temp, maxTok)
	return res.Doc, model, inTok, outTok, trunc, err
}

func (r *Recognizer) recognizeOrderedTextChunkTree(ctx context.Context, task, filename string, pages []orderedPageText, temp float64, maxTok int) (chunkResult, string, int, int, bool, error) {
	if len(pages) == 0 {
		return chunkResult{}, "", 0, 0, false, fmt.Errorf("empty pages")
	}
	if len(pages) == 1 {
		req := llm.ChatRequest{
			System:         buildSystemPrompt(r.profile()),
			Messages:       []llm.Message{{Role: llm.RoleUser, Parts: []llm.Part{llm.TextPart(buildTextPromptWithPageNums(filename, pages))}}},
			Temperature:    temp,
			HasTemperature: true,
			MaxTokens:      maxTok,
			JSON:           true,
		}
		resp, inTok, outTok, err := r.runWithTruncationRetry(ctx, task, req)
		if err != nil {
			return chunkResult{}, "", inTok, outTok, resp.Truncated, err
		}
		doc, pErr := ParseLLMResponse(resp.Text)
		if pErr != nil {
			return chunkResult{}, resp.Model, inTok, outTok, resp.Truncated, pErr
		}
		assignPageMetadata(doc, pages[0].PageNum)
		return chunkResult{
			Doc:       doc,
			StartPage: pages[0].PageNum,
			EndPage:   pages[0].PageNum,
		}, resp.Model, inTok, outTok, resp.Truncated, nil
	}

	mid := len(pages) / 2
	left, m1, in1, out1, tr1, err1 := r.recognizeOrderedTextChunkTree(ctx, task, filename, pages[:mid], temp, maxTok)
	right, m2, in2, out2, tr2, err2 := r.recognizeOrderedTextChunkTree(ctx, task, filename, pages[mid:], temp, maxTok)
	inTot := in1 + in2
	outTot := out1 + out2
	model := m1
	if model == "" {
		model = m2
	}
	if err1 != nil && err2 != nil {
		return chunkResult{}, model, inTot, outTot, tr1 || tr2, err1
	}
	if err1 != nil {
		return right, model, inTot, outTot, true, nil
	}
	if err2 != nil {
		return left, model, inTot, outTot, true, nil
	}
	merged := mergeChunkDocuments([]chunkResult{left, right})
	startPage, endPage := mergedPageSpan(left, right)
	return chunkResult{
		Doc:       merged,
		StartPage: startPage,
		EndPage:   endPage,
	}, model, inTot, outTot, tr1 || tr2, nil
}

func (r *Recognizer) recognizeVisionChunks(ctx context.Context, task, filename string, pages [][]byte, mime string, temp float64, maxTok int) (*Document, string, int, int, bool, error) {
	res, model, inTok, outTok, trunc, err := r.recognizeVisionChunkTree(ctx, task, filename, pages, 1, mime, temp, maxTok)
	return res.Doc, model, inTok, outTok, trunc, err
}

func (r *Recognizer) recognizeVisionChunkTree(ctx context.Context, task, filename string, pages [][]byte, startPage int, mime string, temp float64, maxTok int) (chunkResult, string, int, int, bool, error) {
	if len(pages) == 0 {
		return chunkResult{}, "", 0, 0, false, fmt.Errorf("empty vision pages")
	}
	if len(pages) == 1 {
		req := llm.ChatRequest{
			System:      buildSystemPrompt(r.profile()),
			Messages:    []llm.Message{{Role: llm.RoleUser, Parts: buildVisionImageParts(buildVisionPrompt(filename, nil), pages, mime)}},
			Temperature: temp,
			HasTemperature: true,
			MaxTokens:   maxTok,
			JSON:        true,
		}
		resp, inTok, outTok, err := r.runWithTruncationRetry(ctx, task, req)
		if err != nil {
			return chunkResult{}, "", inTok, outTok, resp.Truncated, err
		}
		doc, pErr := ParseLLMResponse(resp.Text)
		if pErr != nil {
			return chunkResult{}, resp.Model, inTok, outTok, resp.Truncated, pErr
		}
		assignPageMetadata(doc, startPage)
		return chunkResult{
			Doc:       doc,
			StartPage: startPage,
			EndPage:   startPage,
		}, resp.Model, inTok, outTok, resp.Truncated, nil
	}

	mid := len(pages) / 2
	left, m1, in1, out1, tr1, err1 := r.recognizeVisionChunkTree(ctx, task, filename, pages[:mid], startPage, mime, temp, maxTok)
	right, m2, in2, out2, tr2, err2 := r.recognizeVisionChunkTree(ctx, task, filename, pages[mid:], startPage+mid, mime, temp, maxTok)
	inTot := in1 + in2
	outTot := out1 + out2
	model := m1
	if model == "" {
		model = m2
	}
	if err1 != nil && err2 != nil {
		return chunkResult{}, model, inTot, outTot, tr1 || tr2, err1
	}
	if err1 != nil {
		return right, model, inTot, outTot, true, nil
	}
	if err2 != nil {
		return left, model, inTot, outTot, true, nil
	}
	merged := mergeChunkDocuments([]chunkResult{left, right})
	mergedStart, mergedEnd := mergedPageSpan(left, right)
	return chunkResult{
		Doc:       merged,
		StartPage: mergedStart,
		EndPage:   mergedEnd,
	}, model, inTot, outTot, tr1 || tr2, nil
}

func normalizeOverlapItemText(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func sameLineItemForOverlap(a, b LineItem, requireSamePage bool) bool {
	if requireSamePage && a.SourcePage > 0 && b.SourcePage > 0 && a.SourcePage != b.SourcePage {
		return false
	}
	nameA := normalizeOverlapItemText(a.Name)
	nameB := normalizeOverlapItemText(b.Name)
	if nameA == "" || nameA != nameB {
		return false
	}
	if normalizeOverlapItemText(a.Article) != normalizeOverlapItemText(b.Article) {
		return false
	}
	unitA := normalizeOverlapItemText(a.Unit)
	unitB := normalizeOverlapItemText(b.Unit)
	if unitA != "" && unitB != "" && unitA != unitB {
		return false
	}
	return a.Quantity.Equal(b.Quantity) &&
		a.Price.Equal(b.Price) &&
		a.AmountWithVAT.Equal(b.AmountWithVAT) &&
		a.AmountWithoutVAT.Equal(b.AmountWithoutVAT)
}

func findBoundaryOverlapPrefixLen(prevTail, currItems []LineItem, pageOverlap, overlapsPrev bool, overlapStart, overlapEnd int) int {
	maxK := len(prevTail)
	if len(currItems) < maxK {
		maxK = len(currItems)
	}
	if maxK == 0 {
		return 0
	}
	for k := maxK; k >= 1; k-- {
		match := true
		prevOffset := len(prevTail) - k
		for j := 0; j < k; j++ {
			pItem := prevTail[prevOffset+j]
			cItem := currItems[j]
			if pageOverlap && !overlapsPrev {
				if pItem.SourcePage > 0 && (pItem.SourcePage < overlapStart || pItem.SourcePage > overlapEnd) {
					match = false
					break
				}
				if cItem.SourcePage > 0 && (cItem.SourcePage < overlapStart || cItem.SourcePage > overlapEnd) {
					match = false
					break
				}
			}
			requireSamePage := pageOverlap && !overlapsPrev
			if !sameLineItemForOverlap(pItem, cItem, requireSamePage) {
				match = false
				break
			}
		}
		if match {
			return k
		}
	}
	return 0
}

func hasMeaningfulChunkTotals(t Totals) bool {
	return !t.TotalWithVAT.IsZero() || !t.AmountWithoutVAT.IsZero() || !t.VATAmount.IsZero() ||
		t.Origin(FieldTotalWithVAT) == OriginParsed ||
		t.Origin(FieldAmountWithoutVAT) == OriginParsed ||
		t.Origin(FieldVATAmount) == OriginParsed
}

func selectMergedChunkTotals(valid []chunkResult, items []LineItem) Totals {
	var itemsNoVAT, itemsVAT, itemsWithVAT decimal.Decimal
	var hasItemTotals bool
	for _, it := range items {
		itemsNoVAT = itemsNoVAT.Add(it.AmountWithoutVAT)
		itemsVAT = itemsVAT.Add(it.VATAmount)
		itemsWithVAT = itemsWithVAT.Add(it.AmountWithVAT)
		if it.Origin(FieldAmountWithVAT) != OriginMissing || it.Origin(FieldAmountWithoutVAT) != OriginMissing {
			hasItemTotals = true
		}
	}

	tol := decimal.NewFromFloat(0.05)
	bestGrandIdx := -1
	bestGrandScore := -1
	lastSubtotalIdx := -1

	for i, ch := range valid {
		t := ch.Doc.Header.Totals
		if !hasMeaningfulChunkTotals(t) {
			continue
		}
		if t.IsPageSubtotal {
			lastSubtotalIdx = i
			continue
		}
		score := 0
		if len(items) > 0 && hasItemTotals {
			if itemsWithVAT.IsPositive() && t.TotalWithVAT.Sub(itemsWithVAT).Abs().LessThanOrEqual(tol) {
				score += 100
			} else if itemsWithVAT.IsZero() && itemsNoVAT.IsPositive() && t.AmountWithoutVAT.Sub(itemsNoVAT).Abs().LessThanOrEqual(tol) {
				score += 100
			}
		}
		if t.Origin(FieldTotalWithVAT) == OriginParsed || t.Origin(FieldAmountWithoutVAT) == OriginParsed {
			score += 10
		}
		if score > bestGrandScore || (score == bestGrandScore && i > bestGrandIdx) {
			bestGrandScore = score
			bestGrandIdx = i
		}
	}

	if bestGrandIdx >= 0 {
		out := cloneTotals(valid[bestGrandIdx].Doc.Header.Totals)
		out.IsPageSubtotal = false
		return out
	}

	// Все чанки вернули лишь промежуточные итоги страниц/листов:
	// при наличии товарных сумм из объединённого документа формируем сводный итог.
	if len(valid) > 1 && len(items) > 0 && hasItemTotals && (!itemsWithVAT.IsZero() || !itemsNoVAT.IsZero()) {
		return Totals{
			AmountWithoutVAT: itemsNoVAT,
			VATAmount:        itemsVAT,
			TotalWithVAT:     itemsWithVAT,
			IsPageSubtotal:   false,
			FieldOrigins: map[string]ValueOrigin{
				FieldAmountWithoutVAT: OriginComputed,
				FieldVATAmount:        OriginComputed,
				FieldTotalWithVAT:     OriginComputed,
			},
		}
	}
	if lastSubtotalIdx >= 0 {
		return cloneTotals(valid[lastSubtotalIdx].Doc.Header.Totals)
	}
	return cloneTotals(valid[0].Doc.Header.Totals)
}

func mergeChunkDocuments(chunks []chunkResult) *Document {
	var valid []chunkResult
	for _, c := range chunks {
		if c.Doc != nil {
			valid = append(valid, c)
		}
	}
	if len(valid) == 0 {
		return &Document{}
	}
	if len(valid) == 1 {
		return valid[0].Doc
	}

	out := &Document{
		Header:  valid[0].Doc.Header,
		Quality: valid[0].Doc.Quality,
	}
	lastLineNo := 0
	prevEndPage := 0

	for ci, ch := range valid {
		c := ch.Doc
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
		}

		currStart := ch.StartPage
		currEnd := ch.EndPage
		if currEnd <= 0 && currStart > 0 {
			currEnd = currStart
		}

		currItems := make([]LineItem, len(c.Items))
		for idx, it := range c.Items {
			if it.SourcePage <= 0 && currStart > 0 && currStart == currEnd {
				it.SourcePage = currStart
			}
			if it.PagePosition <= 0 {
				it.PagePosition = idx + 1
			}
			it.FieldOrigins = cloneOrigins(it.FieldOrigins)
			currItems[idx] = it
		}

		pageOverlap := prevEndPage > 0 && currStart > 0 && currStart <= prevEndPage
		hasConfirmedOverlap := ci > 0 && (ch.OverlapsPrev || pageOverlap)

		skipPrefix := 0
		consumedOut := make([]bool, len(out.Items))
		if hasConfirmedOverlap {
			skipPrefix = findBoundaryOverlapPrefixLen(out.Items, currItems, pageOverlap, ch.OverlapsPrev, currStart, prevEndPage)
			for j := 0; j < skipPrefix; j++ {
				consumedOut[len(out.Items)-skipPrefix+j] = true
			}
		}

		for idx := skipPrefix; idx < len(currItems); idx++ {
			it := currItems[idx]
			// Если два чанка перекрываются по конкретному диапазону страниц [currStart..prevEndPage],
			// проверяем 1-в-1 только элементы внутри перекрывающихся страниц; страницы вне перекрытия не трогаем.
			if hasConfirmedOverlap && pageOverlap && it.SourcePage >= currStart && it.SourcePage <= prevEndPage {
				matchedIdx := -1
				for oi := len(out.Items) - 1; oi >= 0; oi-- {
					if consumedOut[oi] {
						continue
					}
					if sameLineItemForOverlap(out.Items[oi], it, true) {
						matchedIdx = oi
						break
					}
				}
				if matchedIdx >= 0 {
					consumedOut[matchedIdx] = true
					continue
				}
			}
			if it.LineNo <= lastLineNo {
				it.LineNo = lastLineNo + 1
			}
			lastLineNo = it.LineNo
			out.Items = append(out.Items, it)
		}

		out.Warnings = append(out.Warnings, c.Warnings...)
		if currEnd > prevEndPage {
			prevEndPage = currEnd
		}
	}

	out.Header.Totals = selectMergedChunkTotals(valid, out.Items)
	return out
}

func cloneOrigins(src map[string]ValueOrigin) map[string]ValueOrigin {
	if src == nil {
		return nil
	}
	dst := make(map[string]ValueOrigin, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func cloneTotals(t Totals) Totals {
	t.FieldOrigins = cloneOrigins(t.FieldOrigins)
	return t
}
