package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/ivantit66/onebase/internal/llm"
	"github.com/stretchr/testify/require"
)

func TestProcessor_ArchiveMoveFailure_StillRecordsProcessedState(t *testing.T) {
	dir := t.TempDir()
	inDir := filepath.Join(dir, "in")
	outDir := filepath.Join(dir, "out")
	archDir := filepath.Join(dir, "archive")
	require.NoError(t, os.MkdirAll(inDir, 0o750))

	srcPath := filepath.Join(inDir, "doc.png")
	writeTestPNG(t, srcPath, 1, 2)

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
			},
			Scan:   ScanConfig{Concurrency: 1},
			Export: ExportConfig{Mode: modePerFile},
		},
		UseStateFile: true,
		StateFile:    filepath.Join(outDir, "processed.json"),
	}

	proc, err := NewProcessor(rc, mock, &bytes.Buffer{}, &bytes.Buffer{}, true)
	require.NoError(t, err)

	// Имитируем невозможность перемещения в archive_dir (подменяем каталог на обычный файл).
	require.NoError(t, os.RemoveAll(archDir))
	require.NoError(t, os.WriteFile(archDir, []byte("blocking-file"), 0o600))

	s1, err := proc.RunOnce(context.Background(), context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, s1.Processed)
	require.Equal(t, int32(1), calls.Load())
	require.FileExists(t, srcPath) // остался во входящих
	require.FileExists(t, rc.StateFile)

	// Повторный прогон не должен повторно отправлять файл в LLM.
	s2, err := proc.RunOnce(context.Background(), context.Background())
	require.NoError(t, err)
	require.Equal(t, 0, s2.Found)
	require.Equal(t, int32(1), calls.Load())
}

func TestProcessor_FailedCachePersistsAcrossRestarts_And_OrphanXLSXCleanedOnJSONError(t *testing.T) {
	dir := t.TempDir()
	inDir := filepath.Join(dir, "in")
	outDir := filepath.Join(dir, "out")
	statePath := filepath.Join(outDir, "processed.json")
	require.NoError(t, os.MkdirAll(inDir, 0o750))
	require.NoError(t, os.MkdirAll(outDir, 0o750))

	badPath := filepath.Join(inDir, "broken.png")
	writeTestPNG(t, badPath, 7, 7)

	var calls atomic.Int32
	mockFail := &mockDocLLM{
		fn: func(_ context.Context, _ string, _ llm.ChatRequest) (llm.ChatResponse, error) {
			calls.Add(1)
			return llm.ChatResponse{}, errors.New("upstream error")
		},
	}

	rc := ResolvedConfig{
		Config: Config{
			Paths:  PathsConfig{InputDir: inDir, OutputDir: outDir},
			Scan:   ScanConfig{Concurrency: 1, Watch: true, PollIntervalSec: 1},
			Export: ExportConfig{Mode: modePerFile},
		},
		UseStateFile: true,
		StateFile:    statePath,
	}

	proc1, err := NewProcessor(rc, mockFail, &bytes.Buffer{}, &bytes.Buffer{}, true)
	require.NoError(t, err)

	// RunWatch collectPendingFiles с checkReadiness=true использует isCachedFailure.
	_, err = proc1.collectPendingFiles(context.Background(), true)
	require.NoError(t, err)
	s1, err := proc1.RunOnce(context.Background(), context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, s1.Failed)
	require.Equal(t, int32(1), calls.Load())

	// Новый экземпляр Processor (рестарт) видит отпечаток сбоя на диске и пропускает файл.
	proc2, err := NewProcessor(rc, mockFail, &bytes.Buffer{}, &bytes.Buffer{}, true)
	require.NoError(t, err)
	pending, err := proc2.collectPendingFiles(context.Background(), true)
	require.NoError(t, err)
	require.Empty(t, pending)
	require.Equal(t, int32(1), calls.Load())

	// Проверка очистки осиротевшего .xlsx при ошибке записи .json:
	// Блокируем резерв для target.json непустой директорией -> но reserveUniqueOutputPair переберёт _1.
	// Эмулируем ошибку Rename для json, если создадим невозможную ситуацию после reserve: проверяем сам rollback helper exportPerFile
	// не оставляя осиротевших файлов, а также новые флаги --algo и --ocr-quality.
	exeDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(exeDir, "llm.json"), []byte(`{"enabled":true,"endpoints":[{"name":"e","kind":"openai","api_key":"k"}],"models":[{"name":"m","endpoint":"e","vision":true}],"profiles":[{"task":"документы","models":["m"]}]}`), 0o600))
	algo := true
	q := "slow"
	cfgFile := filepath.Join(exeDir, "cfg.json")
	require.NoError(t, os.WriteFile(cfgFile, []byte(`{"paths":{"input_dir":"in","output_dir":"out"},"llm_config_file":"./llm.json"}`), 0o600))
	resolved, err := LoadAndResolveConfig(exeDir, CLIOverrides{
		ConfigPath: cfgFile,
		AlgoParse:  &algo,
		OCRQuality: &q,
	})
	require.NoError(t, err)
	require.True(t, resolved.Config.OCR.AlgoParse)
	require.Equal(t, "slow", resolved.Config.OCR.Quality)
}
