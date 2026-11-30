package dococr

import (
	"context"
	"os"
	"path/filepath"
	"sort"
)

const defaultMaxPDFRenderPages = 8

// renderPDFPagesToPNG растеризует страницы PDF в PNG-изображения (до maxPages)
// для передачи в локальные Vision/OCR-модели (LM Studio, Ollama), не принимающие PDF напрямую.
func renderPDFPagesToPNG(ctx context.Context, pdfBytes []byte, maxPages int) ([][]byte, error) {
	if len(pdfBytes) == 0 {
		return nil, nil
	}
	if maxPages <= 0 {
		maxPages = defaultMaxPDFRenderPages
	}
	tmpDir, err := os.MkdirTemp("", "onebase-pdfocr-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	pdfPath := filepath.Join(tmpDir, "input.pdf")
	if err := os.WriteFile(pdfPath, pdfBytes, 0o600); err != nil {
		return nil, err
	}

	if err := renderPDFToPNGDir(ctx, pdfPath, tmpDir, maxPages); err != nil {
		return nil, err
	}

	matches, err := filepath.Glob(filepath.Join(tmpDir, "page_*.png"))
	if err != nil || len(matches) == 0 {
		return nil, err
	}
	sort.Strings(matches)

	pages := make([][]byte, 0, len(matches))
	for _, p := range matches {
		b, readErr := os.ReadFile(p)
		if readErr == nil && len(b) > 0 {
			_, norm := normalizeVisionImage("image/png", b)
			pages = append(pages, norm)
		}
	}
	return pages, nil
}
