package dococr

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"sync"
	"testing"

	"github.com/ivantit66/onebase/internal/llm"
	"github.com/stretchr/testify/require"
)

type recordingStageClient struct {
	mu    sync.Mutex
	calls []string
}

func (c *recordingStageClient) Run(_ context.Context, task string, req llm.ChatRequest) (llm.ChatResponse, error) {
	c.mu.Lock()
	c.calls = append(c.calls, task)
	c.mu.Unlock()

	if !req.JSON {
		return llm.ChatResponse{
			Text: `Счет на оплату № 101 от 19.11.2026
Тиркабель ООО, ф/к 0200045688
Покупатель: ГОУ ПГУ, ф/к 0200015584
Товар 1 шт 100.00 100.00
Итого: 100.00`,
			Model: "paddleocr-vl-1.6",
		}, nil
	}
	return llm.ChatResponse{
		Text: `{
  "header": {
    "doc_type": "СчетНаОплату",
    "number": "101",
    "date": "2026-11-19",
    "currency": "RUB",
    "seller": {"name": "Тиркабель ООО", "inn": "0200045688"},
    "buyer": {"name": "ГОУ ПГУ", "inn": "0200015584"},
    "totals": {"amount_without_vat": 100.00, "vat_amount": 0, "total_with_vat": 100.00}
  },
  "items": [
    {"line_no": 1, "name": "Товар", "unit": "шт", "quantity": 1, "price": 100.00, "vat_rate": "Без НДС", "amount_without_vat": 100.00, "vat_amount": 0, "amount_with_vat": 100.00}
  ]
}`,
		Model: "lfm3-1.7b-looped",
	}, nil
}

func TestRecognizeBatchBytes_RunsStage1BeforeStage2AcrossAllFiles(t *testing.T) {
	var buf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 12, 12))
	img.Set(1, 1, color.Black)
	require.NoError(t, png.Encode(&buf, img))
	imgBytes := buf.Bytes()

	cli := &recordingStageClient{}
	rec := NewRecognizer(cli, Options{
		Profile:     ProfileRU,
		TwoStageOCR: true,
		Task:        llm.TaskDocuments,
		TextTask:    llm.TaskAnalysis,
	})

	files := []BatchInputFile{
		{Filename: "scan1.png", Data: imgBytes},
		{Filename: "scan2.png", Data: imgBytes},
		{Filename: "scan3.png", Data: imgBytes},
	}

	var phases []int
	results := rec.RecognizeBatchBytes(context.Background(), files, func(stage, current, total int, filename string) {
		phases = append(phases, stage)
	})

	require.Len(t, results, 3)
	for _, r := range results {
		require.NoError(t, r.Error)
		require.NotNil(t, r.Document)
		require.Equal(t, "101", r.Document.Header.Number)
	}

	// Сначала ВСЕ вызовы Stage 1 ("документы" = PaddleOCR), затем ВСЕ вызовы Stage 2 ("анализ" = LFM3).
	wantCalls := []string{
		llm.TaskDocuments, llm.TaskDocuments, llm.TaskDocuments,
		llm.TaskAnalysis, llm.TaskAnalysis, llm.TaskAnalysis,
	}
	require.Equal(t, wantCalls, cli.calls)
	require.Equal(t, []int{1, 1, 1, 2, 2, 2}, phases)
}
