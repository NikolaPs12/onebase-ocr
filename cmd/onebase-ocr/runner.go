package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ivantit66/onebase/internal/dococr"
)

type fileStamp struct {
	size    int64
	modNano int64
}

// RunSummary содержит статистику одного прогона обработки документов.
type RunSummary struct {
	Found             int
	Processed         int
	OK                int
	Warnings          int
	StatusErrs        int
	Rejected          int
	Failed            int
	Outputs           []string
	DiagnosticOutputs []string
	Interrupted       bool
}

// HasErrors возвращает true, если были ошибки чтения/распознавания, документы со StatusErrors
// или документы, отклонённые строгой проверкой (strict=true).
func (s RunSummary) HasErrors() bool {
	return s.Failed > 0 || s.StatusErrs > 0 || s.Rejected > 0
}

// Processor управляет сбором, распознаванием, экспортом и перемещением документов.
type Processor struct {
	cfg           ResolvedConfig
	rec           *dococr.Recognizer
	store         *ProcessedStore
	out           io.Writer
	errOut        io.Writer
	quiet         bool
	stabilityWait time.Duration
	now           func() time.Time

	fileMu      sync.Mutex
	logMu       sync.Mutex
	failedCache map[string]fileStamp
}

// NewProcessor создаёт Processor поверх ResolvedConfig и dococr.LLMClient.
func NewProcessor(cfg ResolvedConfig, client dococr.LLMClient, out, errOut io.Writer, quiet bool) (*Processor, error) {
	if out == nil {
		out = io.Discard
	}
	if errOut == nil {
		errOut = io.Discard
	}
	if err := ensureWorkDirs(cfg); err != nil {
		return nil, err
	}

	var store *ProcessedStore
	statePath := cfg.StateFile
	if !cfg.UseStateFile && !cfg.InputIsFile && cfg.Config.Paths.OutputDir != "" {
		if statePath == "" {
			statePath = filepath.Join(cfg.Config.Paths.OutputDir, "processed.json")
		}
	}
	if cfg.UseStateFile || statePath != "" {
		if statePath != "" {
			_ = os.MkdirAll(filepath.Dir(statePath), 0o750)
			st, err := LoadProcessedStore(statePath)
			if err != nil {
				return nil, err
			}
			store = st
		}
	}

	rec := dococr.NewRecognizer(client, dococr.Options{
		Profile:         cfg.Config.OCR.Profile,
		ForceVision:     cfg.Config.OCR.ForceVision,
		HybridPDFVision: cfg.Config.OCR.HybridPDF,
		TwoStageOCR:     cfg.Config.OCR.TwoStageOCR,
		VerifyWithOCR:   cfg.Config.OCR.VerifyOCR,
		AlgoParse:       cfg.Config.OCR.AlgoParse,
		OCRQuality:      cfg.Config.OCR.Quality,
	})

	return &Processor{
		cfg:           cfg,
		rec:           rec,
		store:         store,
		out:           out,
		errOut:        errOut,
		quiet:         quiet,
		stabilityWait: 400 * time.Millisecond,
		now:           time.Now,
		failedCache:   make(map[string]fileStamp),
	}, nil
}

func (p *Processor) logf(format string, a ...any) {
	if p.quiet {
		return
	}
	p.logMu.Lock()
	defer p.logMu.Unlock()
	_, _ = fmt.Fprintf(p.out, format+"\n", a...)
}

func (p *Processor) errLogf(format string, a ...any) {
	p.logMu.Lock()
	defer p.logMu.Unlock()
	_, _ = fmt.Fprintf(p.errOut, format+"\n", a...)
}

// RunOnce выполняет один цикл сбора и обработки документов.
func (p *Processor) RunOnce(stopCtx, workCtx context.Context) (RunSummary, error) {
	files, err := p.collectPendingFiles(stopCtx, false)
	if err != nil {
		return RunSummary{}, err
	}
	if len(files) == 0 {
		p.logf("Новых документов для распознавания не найдено.")
		return RunSummary{}, nil
	}
	return p.processFiles(stopCtx, workCtx, files)
}

// RunWatch запускает постоянный мониторинг входного каталога до отмены stopCtx.
// При получении сигнала завершения текущий обрабатываемый документ доводится до конца.
func (p *Processor) RunWatch(stopCtx, workCtx context.Context) error {
	interval := time.Duration(p.cfg.Config.Scan.PollIntervalSec) * time.Second
	p.logf("Режим мониторинга запущен: %s (интервал %s, потоков %d). Для остановки нажмите Ctrl+C.",
		p.cfg.Config.Paths.InputDir, interval, p.cfg.Config.Scan.Concurrency)

	runCycle := func() error {
		files, err := p.collectPendingFiles(stopCtx, true)
		if err != nil {
			if stopCtx.Err() != nil {
				return nil
			}
			p.errLogf("Ошибка сканирования каталога: %v", err)
			return nil
		}
		if len(files) == 0 {
			return nil
		}
		summary, err := p.processFiles(stopCtx, workCtx, files)
		if err != nil {
			p.errLogf("Ошибка пакетной обработки: %v", err)
			return nil
		}
		p.printSummary(summary)
		return nil
	}

	if err := runCycle(); err != nil {
		return err
	}
	if stopCtx.Err() != nil {
		return nil
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-stopCtx.Done():
			return nil
		case <-ticker.C:
			if err := runCycle(); err != nil {
				return err
			}
		}
	}
}

func (p *Processor) collectPendingFiles(ctx context.Context, checkReadiness bool) ([]string, error) {
	target := p.cfg.Config.Paths.InputDir
	rawFiles, err := dococr.CollectFiles(target, p.cfg.Config.Scan.Recursive)
	if err != nil {
		if !p.cfg.InputIsFile && strings.Contains(err.Error(), "не найдено файлов") {
			return nil, nil
		}
		return nil, err
	}

	var excludedDirs []string
	if !p.cfg.InputIsFile {
		for _, d := range []string{
			p.cfg.Config.Paths.OutputDir,
			p.cfg.Config.Paths.ArchiveDir,
			p.cfg.Config.Paths.ErrorDir,
		} {
			if d != "" && !sameDir(d, target) {
				excludedDirs = append(excludedDirs, d)
			}
		}
	}

	var ready []string
	for _, f := range rawFiles {
		if ctx.Err() != nil {
			break
		}
		skip := false
		for _, ex := range excludedDirs {
			if isSubPath(f, ex) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}

		if p.store != nil {
			done, err := p.store.IsProcessed(f, target)
			if err == nil && done {
				continue
			}
		}

		if checkReadiness {
			if p.isCachedFailure(f) {
				continue
			}
			if !isFileReady(ctx, f, p.stabilityWait) {
				continue
			}
		}
		ready = append(ready, f)
	}
	return ready, nil
}

func (p *Processor) isCachedFailure(path string) bool {
	if p.cfg.Config.Paths.ErrorDir != "" && !sameDir(p.cfg.Config.Paths.ErrorDir, p.cfg.Config.Paths.InputDir) {
		return false
	}
	if p.store != nil && p.store.IsFailed(path, p.cfg.Config.Paths.InputDir) {
		return true
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	p.fileMu.Lock()
	stamp, ok := p.failedCache[path]
	p.fileMu.Unlock()
	return ok && stamp.size == info.Size() && stamp.modNano == info.ModTime().UnixNano()
}

func (p *Processor) rememberFailure(path string) {
	if p.cfg.Config.Paths.ErrorDir != "" && !sameDir(p.cfg.Config.Paths.ErrorDir, p.cfg.Config.Paths.InputDir) {
		// rememberFailure вызывается и при ошибке переноса в error_dir.
	}
	info, err := os.Stat(path)
	if err != nil {
		return
	}
	p.fileMu.Lock()
	p.failedCache[path] = fileStamp{size: info.Size(), modNano: info.ModTime().UnixNano()}
	p.fileMu.Unlock()
	if p.store != nil {
		_ = p.store.MarkFailed(path, p.cfg.Config.Paths.InputDir, p.now())
	}
}

type itemOutcome struct {
	path         string
	outPath      string
	diagPath     string
	doc          *dococr.Document
	err          error
	strictFail   bool
	rejectReason string
	done         bool
}

// isApprovedForImport определяет, допускается ли распознанный документ к автоматическому импорту.
// При strict=true допускаются только документы со статусом StatusOK.
func isApprovedForImport(doc *dococr.Document, strict bool) (ok bool, reason string) {
	if doc == nil {
		return false, "документ не распознан"
	}
	if !strict || doc.ValidationStatus == dococr.StatusOK {
		return true, ""
	}

	statusTitle := string(doc.ValidationStatus)
	switch doc.ValidationStatus {
	case dococr.StatusWarnings:
		statusTitle = "Требует проверки"
	case dococr.StatusErrors:
		statusTitle = "Ошибки сверки"
	}

	if len(doc.Warnings) == 0 {
		return false, fmt.Sprintf("отклонён (%s)", statusTitle)
	}

	const maxSummaryWarnings = 5
	var parts []string
	for _, sev := range []dococr.WarningSeverity{dococr.SeverityError, dococr.SeverityWarn, dococr.SeverityInfo} {
		for _, w := range doc.Warnings {
			if w.Severity != sev {
				continue
			}
			msg := strings.TrimSpace(w.Message)
			if msg == "" {
				msg = w.Code
			} else if w.Code != "" {
				msg = fmt.Sprintf("[%s] %s", w.Code, msg)
			}
			parts = append(parts, msg)
			if len(parts) >= maxSummaryWarnings {
				break
			}
		}
		if len(parts) >= maxSummaryWarnings {
			break
		}
	}
	if len(doc.Warnings) > len(parts) {
		parts = append(parts, fmt.Sprintf("и ещё %d замечаний", len(doc.Warnings)-len(parts)))
	}
	return false, fmt.Sprintf("отклонён (%s): %s", statusTitle, strings.Join(parts, "; "))
}

func (p *Processor) processFiles(stopCtx, workCtx context.Context, files []string) (RunSummary, error) {
	summary := RunSummary{Found: len(files)}
	p.logf("Найдено документов для распознавания: %d", len(files))

	type job struct {
		idx  int
		path string
	}
	jobs := make(chan job, len(files))
	for i, f := range files {
		jobs <- job{idx: i, path: f}
	}
	close(jobs)

	workers := p.cfg.Config.Scan.Concurrency
	if workers <= 0 {
		workers = defaultConcurrency
	}
	if workers > len(files) {
		workers = len(files)
	}

	outcomes := make([]itemOutcome, len(files))
	isPerFile := p.cfg.Config.Export.Mode == modePerFile

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				if stopCtx.Err() != nil {
					return
				}
				var j job
				var ok bool
				select {
				case <-stopCtx.Done():
					return
				case j, ok = <-jobs:
					if !ok {
						return
					}
				}
				if stopCtx.Err() != nil {
					return
				}

				out := p.processSingleFile(workCtx, j.idx+1, len(files), j.path, isPerFile)
				outcomes[j.idx] = out
			}
		}()
	}
	wg.Wait()

	if stopCtx.Err() != nil {
		summary.Interrupted = true
	}

	var batchDocs []*dococr.Document
	var batchRejected []dococr.RejectedDocument
	var batchErrors []dococr.FileError
	var completedOutputs []string
	var diagnosticOutputs []string

	for _, o := range outcomes {
		if !o.done {
			continue
		}
		summary.Processed++
		if o.err != nil {
			summary.Failed++
			batchErrors = append(batchErrors, dococr.FileError{File: o.path, Error: o.err.Error()})
			continue
		}
		if o.doc != nil {
			switch o.doc.ValidationStatus {
			case dococr.StatusOK:
				summary.OK++
			case dococr.StatusWarnings:
				summary.Warnings++
			case dococr.StatusErrors:
				summary.StatusErrs++
			}
			if o.strictFail {
				summary.Rejected++
				batchRejected = append(batchRejected, dococr.RejectedDocument{
					Document: o.doc,
					Reason:   o.rejectReason,
				})
			} else {
				batchDocs = append(batchDocs, o.doc)
			}
		}
		if o.diagPath != "" {
			diagnosticOutputs = append(diagnosticOutputs, o.diagPath)
		}
	}

	if !isPerFile && (len(batchDocs) > 0 || len(batchRejected) > 0 || len(batchErrors) > 0) {
		batchRes := &dococr.BatchResult{
			Documents: batchDocs,
			Errors:    batchErrors,
			Rejected:  batchRejected,
		}
		xlsxPath, err := p.exportBatch(batchRes)
		if err != nil {
			return summary, err
		}
		completedOutputs = append(completedOutputs, xlsxPath)

		// В batch-режиме переносим исходники только после успешной записи сводного Excel.
		for _, o := range outcomes {
			if !o.done {
				continue
			}
			p.finalizeSourceFile(o.path, o.err != nil || o.strictFail, xlsxPath, o.doc)
		}
	}

	if isPerFile {
		summary.Outputs = collectPerFileOutputs(outcomes)
		summary.DiagnosticOutputs = diagnosticOutputs
	} else {
		summary.Outputs = completedOutputs
	}
	return summary, nil
}

func collectPerFileOutputs(outcomes []itemOutcome) []string {
	var out []string
	for _, o := range outcomes {
		if o.outPath != "" {
			out = append(out, o.outPath)
		}
	}
	return out
}

func (p *Processor) processSingleFile(workCtx context.Context, num, total int, path string, exportImmediately bool) itemOutcome {
	p.logf("[%d/%d] Распознавание %s ...", num, total, filepath.Base(path))

	doc, err := p.rec.RecognizeFile(workCtx, path)
	if err != nil {
		p.errLogf("  [error] %s: %v", filepath.Base(path), err)
		if exportImmediately {
			p.finalizeSourceFile(path, true, "", nil)
		}
		return itemOutcome{path: path, err: err, done: true}
	}

	approved, rejectReason := isApprovedForImport(doc, p.cfg.Config.Export.Strict)
	strictFail := !approved
	p.logDocResult(doc, strictFail, rejectReason)

	var outPath, diagPath string
	if exportImmediately {
		if !strictFail {
			exported, exportErr := p.exportPerFile(path, doc)
			if exportErr != nil {
				p.errLogf("  [error] %s: ошибка экспорта: %v", filepath.Base(path), exportErr)
				p.finalizeSourceFile(path, true, "", doc)
				return itemOutcome{path: path, doc: doc, err: exportErr, done: true}
			}
			outPath = exported
		} else {
			diag, diagErr := p.exportRejectedDiagnostic(path, doc, rejectReason)
			if diagErr != nil {
				p.errLogf("  [warn] %s: не удалось сохранить диагностику: %v", filepath.Base(path), diagErr)
			} else {
				diagPath = diag
			}
		}
		p.finalizeSourceFile(path, strictFail, outPath, doc)
	}

	return itemOutcome{
		path:         path,
		outPath:      outPath,
		diagPath:     diagPath,
		doc:          doc,
		strictFail:   strictFail,
		rejectReason: rejectReason,
		done:         true,
	}
}

func (p *Processor) logDocResult(doc *dococr.Document, strictFail bool, rejectReason string) {
	if doc == nil {
		return
	}
	tag := string(doc.ValidationStatus)
	if strictFail {
		tag = "strict-rejected"
	}
	p.logf("  [%s] %s | %s №%s от %s | %s | %s %s (замечаний: %d)",
		tag,
		doc.Quality.SourceFile,
		doc.Header.DocType,
		doc.Header.Number,
		doc.Header.Date,
		doc.Header.Seller.Name,
		doc.Header.Totals.TotalWithVAT.StringFixed(2),
		doc.Header.Currency,
		len(doc.Warnings),
	)
	if strictFail && rejectReason != "" {
		p.logf("      причина отклонения: %s", rejectReason)
	}
	for _, w := range doc.Warnings {
		p.logf("      - [%s] %s: %s", w.Severity, w.Code, w.Message)
	}
}

func fileStem(srcPath string) string {
	base := filepath.Base(srcPath)
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if stem == "" {
		return "document"
	}
	return stem
}

func writeExportPair(xlsxPath string, xlsxBytes []byte, jsonPath string, jsonPayload any) error {
	if err := writeFileAtomic(xlsxPath, xlsxBytes); err != nil {
		_ = os.Remove(xlsxPath)
		if jsonPath != "" {
			_ = os.Remove(jsonPath)
		}
		return fmt.Errorf("не удалось записать %q: %w", xlsxPath, err)
	}

	if jsonPath != "" {
		raw, err := json.MarshalIndent(jsonPayload, "", "  ")
		if err != nil {
			_ = os.Remove(jsonPath)
			_ = os.Remove(xlsxPath)
			return fmt.Errorf("ошибка сериализации JSON: %w", err)
		}
		if err := writeFileAtomic(jsonPath, raw); err != nil {
			_ = os.Remove(jsonPath)
			_ = os.Remove(xlsxPath)
			return fmt.Errorf("не удалось записать %q: %w", jsonPath, err)
		}
	}
	return nil
}

func (p *Processor) exportPerFile(srcPath string, doc *dococr.Document) (string, error) {
	xlsxBytes, err := dococr.ExportDocumentExcel(doc)
	if err != nil {
		return "", fmt.Errorf("ошибка генерации Excel: %w", err)
	}

	xlsxPath, jsonPath, err := reserveUniqueOutputPair(&p.fileMu, p.cfg.Config.Paths.OutputDir, fileStem(srcPath), p.cfg.Config.Export.WriteJSON)
	if err != nil {
		return "", err
	}

	if err := writeExportPair(xlsxPath, xlsxBytes, jsonPath, doc); err != nil {
		return "", err
	}
	p.logf("  -> Excel: %s", xlsxPath)
	if jsonPath != "" {
		p.logf("  -> JSON:  %s", jsonPath)
	}
	return xlsxPath, nil
}

func (p *Processor) exportRejectedDiagnostic(srcPath string, doc *dococr.Document, reason string) (string, error) {
	diagRes := &dococr.BatchResult{
		Rejected: []dococr.RejectedDocument{{
			Document: doc,
			Reason:   reason,
		}},
	}
	xlsxBytes, err := dococr.ExportExcel(diagRes)
	if err != nil {
		return "", fmt.Errorf("ошибка генерации диагностического Excel: %w", err)
	}

	diagDir := p.cfg.Config.Paths.ErrorDir
	if diagDir == "" || sameDir(diagDir, p.cfg.Config.Paths.InputDir) {
		diagDir = filepath.Join(p.cfg.Config.Paths.OutputDir, "diagnostics")
	}
	if err := os.MkdirAll(diagDir, 0o750); err != nil {
		return "", fmt.Errorf("не удалось создать каталог диагностики %q: %w", diagDir, err)
	}

	xlsxPath, jsonPath, err := reserveUniquePairWithExt(&p.fileMu, diagDir, fileStem(srcPath), ".diagnostic.xlsx", ".diagnostic.json", p.cfg.Config.Export.WriteJSON)
	if err != nil {
		return "", err
	}

	if err := writeExportPair(xlsxPath, xlsxBytes, jsonPath, diagRes.Rejected[0]); err != nil {
		return "", err
	}
	p.logf("  -> Диагностика: %s", xlsxPath)
	if jsonPath != "" {
		p.logf("  -> Диагн.JSON: %s", jsonPath)
	}
	return xlsxPath, nil
}

func (p *Processor) exportBatch(res *dococr.BatchResult) (string, error) {
	xlsxBytes, err := dococr.ExportExcel(res)
	if err != nil {
		return "", fmt.Errorf("ошибка генерации сводного Excel: %w", err)
	}

	stem := "ocr_report_" + p.now().Format("2006-01-02_15-04-05")
	xlsxPath, jsonPath, err := reserveUniqueOutputPair(&p.fileMu, p.cfg.Config.Paths.OutputDir, stem, p.cfg.Config.Export.WriteJSON)
	if err != nil {
		return "", err
	}

	if err := writeExportPair(xlsxPath, xlsxBytes, jsonPath, res); err != nil {
		return "", err
	}
	p.logf("Сводный Excel-отчёт сохранён: %s", xlsxPath)
	if jsonPath != "" {
		p.logf("Сводный JSON-отчёт сохранён:  %s", jsonPath)
	}

	return xlsxPath, nil
}

func (p *Processor) finalizeSourceFile(srcPath string, isFailed bool, outputFile string, doc *dococr.Document) {
	if isFailed {
		errDir := p.cfg.Config.Paths.ErrorDir
		if errDir != "" && !sameDir(errDir, p.cfg.Config.Paths.InputDir) {
			dst, err := moveFileWithCollision(&p.fileMu, srcPath, errDir)
			if err != nil {
				p.errLogf("  [warn] не удалось перенести ошибочный файл в error_dir: %v", err)
				p.rememberFailure(srcPath)
			} else {
				p.logf("  -> в ошибки: %s", dst)
			}
		} else {
			p.rememberFailure(srcPath)
		}
		return
	}

	archDir := p.cfg.Config.Paths.ArchiveDir
	if archDir != "" && !sameDir(archDir, p.cfg.Config.Paths.InputDir) {
		dst, err := moveFileWithCollision(&p.fileMu, srcPath, archDir)
		if err != nil {
			p.errLogf("  [warn] не удалось перенести файл в archive_dir: %v", err)
			if p.store != nil {
				status := "ok"
				if doc != nil {
					status = string(doc.ValidationStatus)
				}
				_ = p.store.MarkProcessed(srcPath, p.cfg.Config.Paths.InputDir, outputFile, status, p.now())
			}
			return
		}
		p.logf("  -> в архив: %s", dst)
		return
	}

	if p.store != nil {
		status := "ok"
		if doc != nil {
			status = string(doc.ValidationStatus)
		}
		if err := p.store.MarkProcessed(srcPath, p.cfg.Config.Paths.InputDir, outputFile, status, p.now()); err != nil {
			p.errLogf("  [warn] не удалось обновить файл состояния %q: %v", p.cfg.StateFile, err)
		}
	}
}

func (p *Processor) printSummary(s RunSummary) {
	p.logf("Итого: обработано %d из %d (OK: %d, требует проверки: %d, ошибки сверки: %d, отклонено strict: %d, сбои: %d)",
		s.Processed, s.Found, s.OK, s.Warnings, s.StatusErrs, s.Rejected, s.Failed)
	if s.Interrupted {
		p.logf("Обработка остановлена по сигналу завершения после текущего документа.")
	}
}
