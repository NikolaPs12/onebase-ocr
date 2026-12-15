package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ivantit66/onebase/internal/dococr"
	"github.com/ivantit66/onebase/internal/llm"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
)

type mockDocLLM struct {
	fn func(ctx context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error)
}

var _ dococr.LLMClient = (*mockDocLLM)(nil)

func (m *mockDocLLM) Run(ctx context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error) {
	return m.fn(ctx, task, req)
}

const validDocJSON = `{
	"header": {
		"doc_type": "УПД",
		"number": "УПД-42",
		"date": "2026-05-15",
		"currency": "RUB",
		"seller": {"name": "ООО Ромашка", "inn": "7707083893", "kpp": "773601001", "ogrn": "1027700132195", "bik": "044525225"},
		"buyer": {"name": "ИП Иванов И.И.", "inn": "500100732259"},
		"contract": "Договор № 1",
		"totals": {"amount_without_vat": "1000.00", "vat_amount": "200.00", "total_with_vat": "1200.00"}
	},
	"items": [
		{
			"line_no": 1,
			"name": "Бумага А4",
			"unit": "пач",
			"quantity": "2",
			"price": "500.00",
			"vat_rate": "20%",
			"amount_without_vat": "1000.00",
			"vat_amount": "200.00",
			"amount_with_vat": "1200.00",
			"confidence": 0.99
		}
	],
	"quality": {"confidence": 0.98}
}`

// badMathDocJSON содержит расхождение сумм (StatusErrors при сверке).
const badMathDocJSON = `{
	"header": {
		"doc_type": "УПД",
		"number": "ERR-1",
		"date": "2026-05-15",
		"currency": "RUB",
		"seller": {"name": "ООО Ромашка", "inn": "7707083893"},
		"buyer": {"name": "ИП Иванов И.И.", "inn": "500100732259"},
		"totals": {"amount_without_vat": "1000.00", "vat_amount": "200.00", "total_with_vat": "9999.00"}
	},
	"items": [
		{
			"line_no": 1,
			"name": "Товар",
			"unit": "шт",
			"quantity": "1",
			"price": "1000.00",
			"vat_rate": "20%",
			"amount_without_vat": "1000.00",
			"vat_amount": "200.00",
			"amount_with_vat": "1200.00"
		}
	],
	"quality": {"confidence": 0.95}
}`

func writeTestPNG(t *testing.T, path string, extra ...byte) {
	t.Helper()
	data := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, extra...)
	require.NoError(t, os.WriteFile(path, data, 0o600))
}

func TestLoadAndResolveConfig_RelativeToExeAndConfigDir(t *testing.T) {
	exeDir := t.TempDir()
	otherCWD := t.TempDir()
	t.Chdir(otherCWD) // Имитация запуска из C:\Windows\System32 планировщиком или по ярлыку.

	t.Setenv("TEST_OCR_KEY", "secret-from-env")

	llmJSON := `{
		"enabled": true,
		"endpoints": [{"name": "ep", "kind": "openai", "api_key": "env:TEST_OCR_KEY"}],
		"models": [{"name": "gpt-4o-mini", "endpoint": "ep", "vision": true}],
		"profiles": [{"task": "документы", "models": ["gpt-4o-mini"]}]
	}`
	require.NoError(t, os.WriteFile(filepath.Join(exeDir, "llm.json"), []byte(llmJSON), 0o600))

	cfgJSON := `{
		"paths": {
			"input_dir": "./scans/in",
			"output_dir": "./scans/out",
			"archive_dir": "./scans/archive",
			"error_dir": "./scans/err"
		},
		"scan": {
			"recursive": true,
			"concurrency": 4,
			"watch": true,
			"poll_interval_sec": 15
		},
		"ocr": {
			"force_vision": true,
			"hybrid_pdf": true
		},
		"export": {
			"mode": "batch",
			"write_json": true,
			"strict": true
		},
		"llm_config_file": "./llm.json"
	}`
	require.NoError(t, os.WriteFile(filepath.Join(exeDir, "ocr-config.json"), []byte(cfgJSON), 0o600))

	once := true
	rc, err := LoadAndResolveConfig(exeDir, CLIOverrides{Once: &once})
	require.NoError(t, err)

	require.Equal(t, filepath.Join(exeDir, "scans", "in"), rc.Config.Paths.InputDir)
	require.Equal(t, filepath.Join(exeDir, "scans", "out"), rc.Config.Paths.OutputDir)
	require.Equal(t, filepath.Join(exeDir, "scans", "archive"), rc.Config.Paths.ArchiveDir)
	require.Equal(t, filepath.Join(exeDir, "scans", "err"), rc.Config.Paths.ErrorDir)
	require.Equal(t, filepath.Join(exeDir, "llm.json"), rc.LLMSource)
	require.True(t, rc.Config.Scan.Recursive)
	require.Equal(t, 4, rc.Config.Scan.Concurrency)
	require.False(t, rc.Config.Scan.Watch, "--once должен переопределять watch: true из JSON")
	require.Equal(t, 15, rc.Config.Scan.PollIntervalSec)
	require.True(t, rc.Config.OCR.ForceVision)
	require.True(t, rc.Config.OCR.HybridPDF)
	require.Equal(t, modeBatch, rc.Config.Export.Mode)
	require.True(t, rc.Config.Export.WriteJSON)
	require.True(t, rc.Config.Export.Strict)

	// Проверка --config в отдельной папке, когда CWD совершенно другой.
	customDir := t.TempDir()
	customCfgPath := filepath.Join(customDir, "custom.json")
	customCfg := `{
		"paths": {"input_dir": "in_custom", "output_dir": "out_custom"},
		"llm": {
			"enabled": true,
			"endpoints": [{"name": "local", "kind": "compatible", "base_url": "http://127.0.0.1:1234/v1", "api_key": "file:./api.key"}],
			"models": [{"name": "glm-ocr", "endpoint": "local", "vision": true}],
			"profiles": [{"task": "документы", "models": ["glm-ocr"]}]
		}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(customDir, "api.key"), []byte("file-secret\n"), 0o600))
	require.NoError(t, os.WriteFile(customCfgPath, []byte(customCfg), 0o600))

	rc2, err := LoadAndResolveConfig(exeDir, CLIOverrides{ConfigPath: customCfgPath})
	require.NoError(t, err)
	require.Equal(t, filepath.Join(customDir, "in_custom"), rc2.Config.Paths.InputDir)
	require.Equal(t, filepath.Join(customDir, "out_custom"), rc2.Config.Paths.OutputDir)
	require.Equal(t, "inline(ocr-config.json)", rc2.LLMSource)
	chain, err := rc2.LLM.Resolve(llm.TaskDocuments)
	require.NoError(t, err)
	require.Equal(t, "file-secret", chain[0].Endpoint.APIKey)
}

func TestValidateLLMConfig_ChecksDocumentsProfileAndVision(t *testing.T) {
	exeDir := t.TempDir()
	baseCfg := func(llmBlock string) string {
		return `{"paths":{"input_dir":"in","output_dir":"out"},"llm":` + llmBlock + `}`
	}

	// Выключенный LLM.
	p1 := filepath.Join(exeDir, "disabled.json")
	require.NoError(t, os.WriteFile(p1, []byte(baseCfg(`{"enabled":false}`)), 0o600))
	_, err := LoadAndResolveConfig(exeDir, CLIOverrides{ConfigPath: p1})
	require.Error(t, err)
	require.Contains(t, err.Error(), "выключен")

	// Нет профиля "документы".
	p2 := filepath.Join(exeDir, "noprofile.json")
	require.NoError(t, os.WriteFile(p2, []byte(baseCfg(`{
		"enabled": true,
		"endpoints": [{"name":"e","kind":"openai","api_key":"k"}],
		"models": [{"name":"m","endpoint":"e","vision":true}],
		"profiles": [{"task":"анализ","models":["m"]}]
	}`)), 0o600))
	_, err = LoadAndResolveConfig(exeDir, CLIOverrides{ConfigPath: p2})
	require.Error(t, err)
	require.Contains(t, err.Error(), llm.TaskDocuments)

	// В профиле "документы" нет модели с vision: true.
	p3 := filepath.Join(exeDir, "novision.json")
	require.NoError(t, os.WriteFile(p3, []byte(baseCfg(`{
		"enabled": true,
		"endpoints": [{"name":"e","kind":"openai","api_key":"k"}],
		"models": [{"name":"m","endpoint":"e","vision":false}],
		"profiles": [{"task":"документы","models":["m"]}]
	}`)), 0o600))
	_, err = LoadAndResolveConfig(exeDir, CLIOverrides{ConfigPath: p3})
	require.Error(t, err)
	require.Contains(t, err.Error(), "vision")
}

func TestProcessor_PerFileMode_ArchiveErrorsAndCollision(t *testing.T) {
	dir := t.TempDir()
	inDir := filepath.Join(dir, "in")
	outDir := filepath.Join(dir, "out")
	archDir := filepath.Join(dir, "archive")
	errDir := filepath.Join(dir, "errors")
	require.NoError(t, os.MkdirAll(inDir, 0o750))

	writeTestPNG(t, filepath.Join(inDir, "good.png"), 1)
	writeTestPNG(t, filepath.Join(inDir, "bad_math.png"), 2)
	writeTestPNG(t, filepath.Join(inDir, "broken.png"), 3)

	// Предварительно создаём коллизии в out, archive, errors, чтобы проверить суффиксы _1.
	require.NoError(t, os.MkdirAll(outDir, 0o750))
	require.NoError(t, os.MkdirAll(archDir, 0o750))
	require.NoError(t, os.MkdirAll(errDir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(outDir, "good.xlsx"), []byte("old-xlsx"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(outDir, "good.json"), []byte("old-json"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(archDir, "good.png"), []byte("old-arch"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(errDir, "broken.png"), []byte("old-err"), 0o600))

	mock := &mockDocLLM{
		fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
			txt := req.Messages[0].Parts[0].Text
			switch {
			case bytes.Contains([]byte(txt), []byte("good.png")):
				return llm.ChatResponse{Model: "mock-v", Text: validDocJSON}, nil
			case bytes.Contains([]byte(txt), []byte("bad_math.png")):
				return llm.ChatResponse{Model: "mock-v", Text: badMathDocJSON}, nil
			default:
				return llm.ChatResponse{}, errors.New("vision timeout")
			}
		},
	}

	rc := ResolvedConfig{
		Config: Config{
			Paths: PathsConfig{
				InputDir:   inDir,
				OutputDir:  outDir,
				ArchiveDir: archDir,
				ErrorDir:   errDir,
			},
			Scan:   ScanConfig{Concurrency: 2},
			Export: ExportConfig{Mode: modePerFile, WriteJSON: true, Strict: true},
		},
	}

	var stdout, stderr bytes.Buffer
	proc, err := NewProcessor(rc, mock, &stdout, &stderr, false)
	require.NoError(t, err)

	summary, err := proc.RunOnce(context.Background(), context.Background())
	require.NoError(t, err)
	require.Equal(t, 3, summary.Found)
	require.Equal(t, 3, summary.Processed)
	require.Equal(t, 1, summary.OK)
	require.Equal(t, 1, summary.StatusErrs)
	require.Equal(t, 1, summary.Failed)
	require.True(t, summary.HasErrors())

	// Старые файлы не перезаписаны, новые получили суффикс _1.
	oldXlsx, err := os.ReadFile(filepath.Join(outDir, "good.xlsx"))
	require.NoError(t, err)
	require.Equal(t, "old-xlsx", string(oldXlsx))

	newXlsxPath := filepath.Join(outDir, "good_1.xlsx")
	require.FileExists(t, newXlsxPath)
	require.FileExists(t, filepath.Join(outDir, "good_1.json"))

	// Проверяем содержимое созданного Excel через excelize.
	wb, err := excelize.OpenFile(newXlsxPath)
	require.NoError(t, err)
	defer func() { _ = wb.Close() }()
	cell, err := wb.GetCellValue("Реестр документов", "F2")
	require.NoError(t, err)
	require.Equal(t, "УПД-42", cell)

	// Исходники перемещены корректно с учётом коллизий.
	require.NoFileExists(t, filepath.Join(inDir, "good.png"))
	require.NoFileExists(t, filepath.Join(inDir, "bad_math.png"))
	require.NoFileExists(t, filepath.Join(inDir, "broken.png"))

	oldArch, err := os.ReadFile(filepath.Join(archDir, "good.png"))
	require.NoError(t, err)
	require.Equal(t, "old-arch", string(oldArch))
	require.FileExists(t, filepath.Join(archDir, "good_1.png"))

	oldErr, err := os.ReadFile(filepath.Join(errDir, "broken.png"))
	require.NoError(t, err)
	require.Equal(t, "old-err", string(oldErr))
	require.FileExists(t, filepath.Join(errDir, "broken_1.png"))
	require.FileExists(t, filepath.Join(errDir, "bad_math.png"))
	// При strict: true для документа с StatusErrors .xlsx в output_dir не создаётся.
	require.NoFileExists(t, filepath.Join(outDir, "bad_math.xlsx"))
}

func TestProcessor_BatchMode_SummaryExcelAndMoves(t *testing.T) {
	dir := t.TempDir()
	inDir := filepath.Join(dir, "in")
	outDir := filepath.Join(dir, "out")
	archDir := filepath.Join(dir, "archive")
	errDir := filepath.Join(dir, "errors")
	require.NoError(t, os.MkdirAll(inDir, 0o750))

	writeTestPNG(t, filepath.Join(inDir, "doc1.png"), 1)
	writeTestPNG(t, filepath.Join(inDir, "doc2.png"), 2)
	writeTestPNG(t, filepath.Join(inDir, "fail.png"), 3)

	mock := &mockDocLLM{
		fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
			txt := req.Messages[0].Parts[0].Text
			if bytes.Contains([]byte(txt), []byte("fail.png")) {
				return llm.ChatResponse{}, errors.New("bad scan")
			}
			return llm.ChatResponse{Model: "mock-v", Text: validDocJSON}, nil
		},
	}

	rc := ResolvedConfig{
		Config: Config{
			Paths: PathsConfig{
				InputDir:   inDir,
				OutputDir:  outDir,
				ArchiveDir: archDir,
				ErrorDir:   errDir,
			},
			Scan:   ScanConfig{Concurrency: 2},
			Export: ExportConfig{Mode: modeBatch, WriteJSON: true, Strict: false},
		},
	}

	var stdout, stderr bytes.Buffer
	proc, err := NewProcessor(rc, mock, &stdout, &stderr, false)
	require.NoError(t, err)
	proc.now = func() time.Time { return time.Date(2026, 11, 23, 12, 30, 0, 0, time.UTC) }

	summary, err := proc.RunOnce(context.Background(), context.Background())
	require.NoError(t, err)
	require.Equal(t, 3, summary.Found)
	require.Equal(t, 2, summary.OK)
	require.Equal(t, 1, summary.Failed)
	require.Len(t, summary.Outputs, 1)

	expectedXLSX := filepath.Join(outDir, "ocr_report_2026-11-23_12-30-00.xlsx")
	require.Equal(t, expectedXLSX, summary.Outputs[0])
	require.FileExists(t, expectedXLSX)
	require.FileExists(t, filepath.Join(outDir, "ocr_report_2026-11-23_12-30-00.json"))

	// Повторный прогон в ту же секунду не перезаписывает отчёт, а создаёт _1.
	writeTestPNG(t, filepath.Join(inDir, "doc3.png"), 4)
	summary2, err := proc.RunOnce(context.Background(), context.Background())
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Join(outDir, "ocr_report_2026-11-23_12-30-00_1.xlsx")}, summary2.Outputs)

	wb, err := excelize.OpenFile(expectedXLSX)
	require.NoError(t, err)
	defer func() { _ = wb.Close() }()
	rows, err := wb.GetRows("Реестр документов")
	require.NoError(t, err)
	require.Len(t, rows, 4) // шапка + 2 распознанных документа + строка ИТОГО

	require.FileExists(t, filepath.Join(archDir, "doc1.png"))
	require.FileExists(t, filepath.Join(archDir, "doc2.png"))
	require.FileExists(t, filepath.Join(archDir, "doc3.png"))
	require.FileExists(t, filepath.Join(errDir, "fail.png"))
}

func TestProcessor_WithoutArchive_UsesProcessedState(t *testing.T) {
	dir := t.TempDir()
	inDir := filepath.Join(dir, "in")
	outDir := filepath.Join(dir, "out")
	statePath := filepath.Join(dir, "processed.json")
	require.NoError(t, os.MkdirAll(inDir, 0o750))

	srcPath := filepath.Join(inDir, "invoice.png")
	writeTestPNG(t, srcPath, 1, 2, 3)

	var calls atomic.Int32
	mock := &mockDocLLM{
		fn: func(_ context.Context, _ string, _ llm.ChatRequest) (llm.ChatResponse, error) {
			calls.Add(1)
			return llm.ChatResponse{Model: "mock-v", Text: validDocJSON}, nil
		},
	}

	rc := ResolvedConfig{
		Config: Config{
			Paths:  PathsConfig{InputDir: inDir, OutputDir: outDir},
			Scan:   ScanConfig{Concurrency: 1},
			Export: ExportConfig{Mode: modePerFile},
		},
		StateFile:    statePath,
		UseStateFile: true,
	}

	proc, err := NewProcessor(rc, mock, &bytes.Buffer{}, &bytes.Buffer{}, true)
	require.NoError(t, err)

	// Первый запуск распознаёт файл и сохраняет состояние.
	s1, err := proc.RunOnce(context.Background(), context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, s1.Processed)
	require.Equal(t, int32(1), calls.Load())
	require.FileExists(t, srcPath)
	require.FileExists(t, statePath)

	// Повторный запуск того же неизменённого файла не должен тратить вызов LLM.
	proc2, err := NewProcessor(rc, mock, &bytes.Buffer{}, &bytes.Buffer{}, true)
	require.NoError(t, err)
	s2, err := proc2.RunOnce(context.Background(), context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, s2.Found)
	require.Equal(t, int32(1), calls.Load())

	// Изменяем содержимое файла — хэш меняется, файл снова распознаётся.
	writeTestPNG(t, srcPath, 9, 9, 9)
	s3, err := proc2.RunOnce(context.Background(), context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, s3.Processed)
	require.Equal(t, int32(2), calls.Load())
	require.FileExists(t, filepath.Join(outDir, "invoice_1.xlsx"))
}

func TestProcessor_GracefulStopFinishesCurrentDoc(t *testing.T) {
	dir := t.TempDir()
	inDir := filepath.Join(dir, "in")
	outDir := filepath.Join(dir, "out")
	archDir := filepath.Join(dir, "archive")
	require.NoError(t, os.MkdirAll(inDir, 0o750))

	writeTestPNG(t, filepath.Join(inDir, "a.png"), 1)
	writeTestPNG(t, filepath.Join(inDir, "b.png"), 2)

	stopCtx, cancelStop := context.WithCancel(context.Background())
	mock := &mockDocLLM{
		fn: func(_ context.Context, _ string, _ llm.ChatRequest) (llm.ChatResponse, error) {
			// Симулируем приход SIGINT во время обработки первого документа.
			cancelStop()
			time.Sleep(30 * time.Millisecond)
			return llm.ChatResponse{Model: "mock-v", Text: validDocJSON}, nil
		},
	}

	rc := ResolvedConfig{
		Config: Config{
			Paths:  PathsConfig{InputDir: inDir, OutputDir: outDir, ArchiveDir: archDir},
			Scan:   ScanConfig{Concurrency: 1},
			Export: ExportConfig{Mode: modePerFile},
		},
	}

	proc, err := NewProcessor(rc, mock, &bytes.Buffer{}, &bytes.Buffer{}, true)
	require.NoError(t, err)

	summary, err := proc.RunOnce(stopCtx, context.Background())
	require.NoError(t, err)
	require.True(t, summary.Interrupted)
	require.Equal(t, 1, summary.Processed, "текущий документ должен завершиться, а второй — остаться в очереди")
	require.FileExists(t, filepath.Join(outDir, "a.xlsx"))
	require.FileExists(t, filepath.Join(archDir, "a.png"))
	require.FileExists(t, filepath.Join(inDir, "b.png"))
}

func TestIsFileReady_EmptyAndStable(t *testing.T) {
	dir := t.TempDir()
	emptyPath := filepath.Join(dir, "empty.png")
	require.NoError(t, os.WriteFile(emptyPath, nil, 0o600))
	require.False(t, isFileReady(context.Background(), emptyPath, 10*time.Millisecond))

	readyPath := filepath.Join(dir, "ready.png")
	writeTestPNG(t, readyPath, 1, 2, 3)
	require.True(t, isFileReady(context.Background(), readyPath, 20*time.Millisecond))
}

func TestProcessor_RecursiveExcludesOutputArchiveErrorSubdirs(t *testing.T) {
	dir := t.TempDir()
	inDir := filepath.Join(dir, "work")
	outDir := filepath.Join(inDir, "out")
	archDir := filepath.Join(inDir, "archive")
	errDir := filepath.Join(inDir, "errors")
	subDir := filepath.Join(inDir, "sub")
	require.NoError(t, os.MkdirAll(subDir, 0o750))
	require.NoError(t, os.MkdirAll(archDir, 0o750))
	require.NoError(t, os.MkdirAll(errDir, 0o750))

	// Файлы, уже лежащие в archive/errors, не должны повторно собираться при recursive: true.
	writeTestPNG(t, filepath.Join(archDir, "already_archived.png"), 1)
	writeTestPNG(t, filepath.Join(errDir, "already_failed.png"), 2)
	writeTestPNG(t, filepath.Join(subDir, "new_doc.png"), 3)

	var calls atomic.Int32
	mock := &mockDocLLM{
		fn: func(_ context.Context, _ string, _ llm.ChatRequest) (llm.ChatResponse, error) {
			calls.Add(1)
			return llm.ChatResponse{Model: "mock-v", Text: validDocJSON}, nil
		},
	}

	rc := ResolvedConfig{
		Config: Config{
			Paths: PathsConfig{
				InputDir:   inDir,
				OutputDir:  outDir,
				ArchiveDir: archDir,
				ErrorDir:   errDir,
			},
			Scan:   ScanConfig{Recursive: true, Concurrency: 1},
			Export: ExportConfig{Mode: modePerFile},
		},
	}

	proc, err := NewProcessor(rc, mock, &bytes.Buffer{}, &bytes.Buffer{}, true)
	require.NoError(t, err)

	summary, err := proc.RunOnce(context.Background(), context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, summary.Found)
	require.Equal(t, int32(1), calls.Load())
	require.FileExists(t, filepath.Join(outDir, "new_doc.xlsx"))
	require.FileExists(t, filepath.Join(archDir, "new_doc.png"))
}

// incompleteDocJSON содержит пропущенные числовые поля (статус «Требует проверки» / StatusWarnings).
const incompleteDocJSON = `{
	"header": {
		"doc_type": "УПД",
		"number": "WARN-1",
		"date": "2026-05-16",
		"currency": "RUB",
		"seller": {"name": "ООО Ромашка", "inn": "7707083893"},
		"buyer": {"name": "ИП Иванов И.И.", "inn": "500100732259"},
		"totals": {"amount_without_vat": "1000.00", "vat_amount": "0", "total_with_vat": "1000.00"}
	},
	"items": [
		{
			"line_no": 1,
			"name": "Бумага А4",
			"unit": "пач",
			"quantity": null,
			"price": null,
			"vat_rate": "Без НДС",
			"amount_without_vat": "1000.00",
			"vat_amount": "0",
			"amount_with_vat": "1000.00"
		}
	],
	"quality": {"confidence": 0.95}
}`

func TestProcessor_StrictMode_BatchAndPerFile_UnifiedApprovalAndDiagnostics(t *testing.T) {
	runScenario := func(t *testing.T, mode string, badJSON string, expectWarningsCount, expectErrsCount int) {
		t.Helper()
		dir := t.TempDir()
		inDir := filepath.Join(dir, "in")
		outDir := filepath.Join(dir, "out")
		archDir := filepath.Join(dir, "archive")
		errDir := filepath.Join(dir, "errors")
		require.NoError(t, os.MkdirAll(inDir, 0o750))

		writeTestPNG(t, filepath.Join(inDir, "good.png"), 1)
		writeTestPNG(t, filepath.Join(inDir, "incomplete.png"), 2)

		mock := &mockDocLLM{
			fn: func(_ context.Context, _ string, req llm.ChatRequest) (llm.ChatResponse, error) {
				txt := req.Messages[0].Parts[0].Text
				if strings.Contains(txt, "good.png") {
					return llm.ChatResponse{Model: "mock-v", Text: validDocJSON}, nil
				}
				return llm.ChatResponse{Model: "mock-v", Text: badJSON}, nil
			},
		}

		rc := ResolvedConfig{
			Config: Config{
				Paths: PathsConfig{
					InputDir:   inDir,
					OutputDir:  outDir,
					ArchiveDir: archDir,
					ErrorDir:   errDir,
				},
				Scan:   ScanConfig{Concurrency: 2},
				Export: ExportConfig{Mode: mode, WriteJSON: true, Strict: true},
			},
		}

		var stdout, stderr bytes.Buffer
		proc, err := NewProcessor(rc, mock, &stdout, &stderr, false)
		require.NoError(t, err)
		proc.now = func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) }

		summary, err := proc.RunOnce(context.Background(), context.Background())
		require.NoError(t, err)
		require.Equal(t, 2, summary.Found)
		require.Equal(t, 2, summary.Processed)
		require.Equal(t, 1, summary.OK)
		require.Equal(t, expectWarningsCount, summary.Warnings)
		require.Equal(t, expectErrsCount, summary.StatusErrs)
		require.Equal(t, 1, summary.Rejected)
		require.True(t, summary.HasErrors())

		// Исходник корректной накладной в archive_dir, неполной — в error_dir.
		require.FileExists(t, filepath.Join(archDir, "good.png"))
		require.NoFileExists(t, filepath.Join(errDir, "good.png"))
		require.FileExists(t, filepath.Join(errDir, "incomplete.png"))
		require.NoFileExists(t, filepath.Join(archDir, "incomplete.png"))

		if mode == modeBatch {
			require.Len(t, summary.Outputs, 1)
			wb, err := excelize.OpenFile(summary.Outputs[0])
			require.NoError(t, err)
			defer func() { _ = wb.Close() }()

			// Импортные листы содержат ровно 1 документ (good.png).
			regRows, err := wb.GetRows("Реестр документов")
			require.NoError(t, err)
			require.Len(t, regRows, 3) // шапка + 1 документ + ИТОГО
			require.Equal(t, "good.png", regRows[1][1])

			hdrRows, err := wb.GetRows("Реквизиты и шапка")
			require.NoError(t, err)
			require.Len(t, hdrRows, 2) // шапка + 1 документ
			require.Equal(t, "good.png", hdrRows[1][0])

			itemRows, err := wb.GetRows("Позиции")
			require.NoError(t, err)
			require.Len(t, itemRows, 3) // шапка + 1 позиция + ИТОГО
			require.Equal(t, "good.png", itemRows[1][0])

			// В листе «Ошибки и сверка» есть запись о причине отклонения incomplete.png.
			warnRows, err := wb.GetRows("Ошибки и сверка")
			require.NoError(t, err)
			var foundRejected bool
			for _, wr := range warnRows[1:] {
				if len(wr) >= 8 && wr[0] == "incomplete.png" && wr[4] == "STRICT_REJECTED" && strings.Contains(wr[7], "отклонён") {
					foundRejected = true
				}
			}
			require.True(t, foundRejected, "expected STRICT_REJECTED diagnostic row in Ошибки и сверка, got %+v", warnRows)
		} else {
			// В per_file в output_dir выгружается ровно 1 импортный Excel только для корректной накладной.
			require.Equal(t, []string{filepath.Join(outDir, "good.xlsx")}, summary.Outputs)
			require.FileExists(t, filepath.Join(outDir, "good.xlsx"))
			require.NoFileExists(t, filepath.Join(outDir, "incomplete.xlsx"))

			// Диагностика по отклонённой накладной сохранена в error_dir с причиной отклонения.
			diagPath := filepath.Join(errDir, "incomplete.diagnostic.xlsx")
			require.Equal(t, []string{diagPath}, summary.DiagnosticOutputs)
			require.FileExists(t, diagPath)
			require.FileExists(t, filepath.Join(errDir, "incomplete.diagnostic.json"))

			wb, err := excelize.OpenFile(diagPath)
			require.NoError(t, err)
			defer func() { _ = wb.Close() }()

			regRows, err := wb.GetRows("Реестр документов")
			require.NoError(t, err)
			require.Len(t, regRows, 1) // только шапка, без отклонённого документа в импортных листах

			warnRows, err := wb.GetRows("Ошибки и сверка")
			require.NoError(t, err)
			var foundRejected bool
			for _, wr := range warnRows[1:] {
				if len(wr) >= 8 && wr[0] == "incomplete.png" && wr[4] == "STRICT_REJECTED" && strings.Contains(wr[7], "Требует проверки") {
					foundRejected = true
				}
			}
			require.True(t, foundRejected, "expected STRICT_REJECTED diagnostic row, got %+v", warnRows)
		}
	}

	t.Run("batch_strict_with_needs_review_doc", func(t *testing.T) {
		runScenario(t, modeBatch, incompleteDocJSON, 1, 0)
	})
	t.Run("per_file_strict_with_needs_review_doc", func(t *testing.T) {
		runScenario(t, modePerFile, incompleteDocJSON, 1, 0)
	})
	t.Run("batch_strict_with_errors_doc", func(t *testing.T) {
		runScenario(t, modeBatch, badMathDocJSON, 0, 1)
	})
}

func TestProcessor_BatchStrict_AllRejectedStillWritesDiagnosticsAndReturnsExitCode1(t *testing.T) {
	dir := t.TempDir()
	inDir := filepath.Join(dir, "in")
	outDir := filepath.Join(dir, "out")
	archDir := filepath.Join(dir, "archive")
	errDir := filepath.Join(dir, "errors")
	require.NoError(t, os.MkdirAll(inDir, 0o750))
	writeTestPNG(t, filepath.Join(inDir, "only_bad.png"), 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{"role": "assistant", "content": incompleteDocJSON},
			}},
		})
	}))
	defer srv.Close()

	llmCfgPath := filepath.Join(dir, "llm.json")
	require.NoError(t, os.WriteFile(llmCfgPath, []byte(`{
		"enabled": true,
		"endpoints": [{"name":"e","kind":"compatible","base_url":"`+srv.URL+`","api_key":"k"}],
		"models": [{"name":"m","endpoint":"e","vision":true}],
		"profiles": [{"task":"документы","models":["m"]}]
	}`), 0o600))

	cfgPath := filepath.Join(dir, "ocr-config.json")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`{
		"paths": {"input_dir":"in","output_dir":"out","archive_dir":"archive","error_dir":"errors"},
		"export": {"mode":"batch","strict":true},
		"llm_config_file": "./llm.json"
	}`), 0o600))

	var stdout, stderr bytes.Buffer
	code := runMain([]string{"--config", cfgPath, "--once", "--quiet", "--no-pause"}, &stdout, &stderr)
	require.Equal(t, 1, code, "stderr=%s", stderr.String())

	// Исходник перенесён в error_dir, в archive_dir пусто.
	require.FileExists(t, filepath.Join(errDir, "only_bad.png"))
	archEntries, err := os.ReadDir(archDir)
	require.NoError(t, err)
	require.Empty(t, archEntries)

	// Сформирован диагностический сводный отчёт, в котором 0 документов на импорт и есть запись в «Ошибки и сверка».
	outEntries, err := os.ReadDir(outDir)
	require.NoError(t, err)
	var xlsxPath string
	for _, e := range outEntries {
		if strings.HasSuffix(e.Name(), ".xlsx") {
			xlsxPath = filepath.Join(outDir, e.Name())
		}
	}
	require.NotEmpty(t, xlsxPath)

	wb, err := excelize.OpenFile(xlsxPath)
	require.NoError(t, err)
	defer func() { _ = wb.Close() }()
	hdrRows, err := wb.GetRows("Реквизиты и шапка")
	require.NoError(t, err)
	require.Len(t, hdrRows, 1) // 0 документов для импорта
	warnRows, err := wb.GetRows("Ошибки и сверка")
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(warnRows), 2)
}

func TestConfigProfile_JSONAndCLIOverrideAndRunner(t *testing.T) {
	exeDir := t.TempDir()
	inDir := filepath.Join(exeDir, "in")
	outDir := filepath.Join(exeDir, "out")
	archDir := filepath.Join(exeDir, "archive")
	require.NoError(t, os.MkdirAll(inDir, 0o750))
	writeTestPNG(t, filepath.Join(inDir, "md_invoice.png"), 1)

	mdLLMReply := `{
		"header": {
			"doc_type": "Налоговая накладная",
			"number": "MD-991",
			"date": "2025-05-15",
			"currency": "лей",
			"seller": {
				"name": "ООО \"Виноградник\"",
				"inn": "1002600001234",
				"account": "MD24AG000225100013104168",
				"bik": "AGRNMD2X"
			},
			"buyer": {
				"name": "SRL \"Столица\"",
				"inn": "1015600005678",
				"account": "MD72EX000000225198765432",
				"bik": "EXBMMD22"
			},
			"totals": {
				"amount_without_vat": 1000.00,
				"vat_amount": 200.00,
				"total_with_vat": 1200.00
			}
		},
		"items": [
			{
				"line_no": 1,
				"name": "Вино сухое",
				"unit": "шт",
				"quantity": 10,
				"price": 100.00,
				"vat_rate": "20%",
				"amount_without_vat": 1000.00,
				"vat_amount": 200.00,
				"amount_with_vat": 1200.00
			}
		]
	}`

	var reqPayloads []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		reqPayloads = append(reqPayloads, string(raw))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]any{"role": "assistant", "content": mdLLMReply},
			}},
		})
	}))
	defer srv.Close()

	cfgPath := filepath.Join(exeDir, "ocr-config.json")
	cfgJSON := `{
		"paths": {"input_dir": "./in", "output_dir": "./out", "archive_dir": "./archive"},
		"ocr": {"profile": "md"},
		"export": {"mode": "per_file"},
		"llm": {
			"enabled": true,
			"endpoints": [{"name": "e", "kind": "compatible", "base_url": "` + srv.URL + `", "api_key": "k"}],
			"models": [{"name": "m", "endpoint": "e", "vision": true}],
			"profiles": [{"task": "документы", "models": ["m"]}]
		}
	}`
	require.NoError(t, os.WriteFile(cfgPath, []byte(cfgJSON), 0o600))

	rc, err := LoadAndResolveConfig(exeDir, CLIOverrides{ConfigPath: cfgPath})
	require.NoError(t, err)
	require.Equal(t, "md", rc.Config.OCR.Profile)

	// Переопределение через CLI-флаг --profile auto.
	autoProf := "auto"
	rcAuto, err := LoadAndResolveConfig(exeDir, CLIOverrides{ConfigPath: cfgPath, Profile: &autoProf})
	require.NoError(t, err)
	require.Equal(t, "auto", rcAuto.Config.OCR.Profile)

	// Некорректный профиль отклоняется.
	badProf := "invalid-profile"
	_, err = LoadAndResolveConfig(exeDir, CLIOverrides{ConfigPath: cfgPath, Profile: &badProf})
	require.Error(t, err)
	require.Contains(t, err.Error(), "ocr.profile")

	// Полный прогон runMain с --profile md: system-промпт должен содержать IDNO/IBAN,
	// а выходной Excel — MDL и НалоговаяНакладная без ошибок валидации РФ-КПП.
	var stdout, stderr bytes.Buffer
	code := runMain([]string{"--config", cfgPath, "--profile", "md", "--once", "--no-pause"}, &stdout, &stderr)
	require.Equal(t, 0, code, "stdout=%s stderr=%s", stdout.String(), stderr.String())
	require.Contains(t, stdout.String(), "Профиль OCR:  md")
	require.NotEmpty(t, reqPayloads)
	require.Contains(t, reqPayloads[0], "IDNO")
	require.Contains(t, reqPayloads[0], "IBAN")

	xlsxOut := filepath.Join(outDir, "md_invoice.xlsx")
	require.FileExists(t, xlsxOut)
	require.FileExists(t, filepath.Join(archDir, "md_invoice.png"))

	wb, err := excelize.OpenFile(xlsxOut)
	require.NoError(t, err)
	defer func() { _ = wb.Close() }()
	regRows, err := wb.GetRows("Реестр документов")
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(regRows), 2)
	rowJoined := strings.Join(regRows[1], "|")
	require.Contains(t, rowJoined, "MDL")
	require.Contains(t, rowJoined, "НалоговаяНакладная")
}
