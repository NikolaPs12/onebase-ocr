package dococr

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	defaultPDFRenderBatchSize = 8
	defaultPDFRenderWidth     = 1800
	slowPDFRenderWidth        = 2400
)

type pdfRenderResult struct {
	Pages      [][]byte
	TotalPages int
	Truncated  bool
}

// renderPDFPagesToPNG растеризует страницы PDF в PNG-изображения батчами.
// При maxPages <= 0 рендерит все страницы документа; при maxPages > 0 ограничивает
// число страниц и сообщает Truncated = true, если в документе больше страниц.
func renderPDFPagesToPNG(ctx context.Context, pdfBytes []byte, maxPages int) (pdfRenderResult, error) {
	return renderPDFPagesToPNGWithWidth(ctx, pdfBytes, maxPages, defaultPDFRenderWidth)
}

func renderPDFPagesToPNGWithWidth(ctx context.Context, pdfBytes []byte, maxPages, targetWidth int) (pdfRenderResult, error) {
	if len(pdfBytes) == 0 {
		return pdfRenderResult{}, nil
	}
	if targetWidth <= 0 {
		targetWidth = defaultPDFRenderWidth
	}
	tmpDir, err := os.MkdirTemp("", "onebase-pdfocr-*")
	if err != nil {
		return pdfRenderResult{}, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	pdfPath := filepath.Join(tmpDir, "input.pdf")
	if err := os.WriteFile(pdfPath, pdfBytes, 0o600); err != nil {
		return pdfRenderResult{}, err
	}

	var knownTotal int
	start := 1
	for {
		if ctx.Err() != nil {
			return pdfRenderResult{}, ctx.Err()
		}
		end := start + defaultPDFRenderBatchSize - 1
		if maxPages > 0 && end > maxPages {
			end = maxPages
		}
		if maxPages > 0 && start > maxPages {
			break
		}

		total, batchCount, rErr := renderPDFToPNGDirRange(ctx, pdfPath, tmpDir, start, end, targetWidth)
		if rErr != nil {
			if start == 1 {
				return pdfRenderResult{}, rErr
			}
			break
		}
		if total > knownTotal {
			knownTotal = total
		}
		if batchCount == 0 {
			break
		}
		if knownTotal > 0 && end >= knownTotal {
			break
		}
		if maxPages > 0 && end >= maxPages {
			break
		}
		if batchCount < end-start+1 {
			break
		}
		start = end + 1
	}

	matches, err := filepath.Glob(filepath.Join(tmpDir, "page_*.png"))
	if err != nil || len(matches) == 0 {
		return pdfRenderResult{}, err
	}
	sortRenderedPagePaths(matches)

	truncated := false
	if maxPages > 0 {
		if knownTotal > maxPages {
			truncated = true
		} else if knownTotal == 0 && len(matches) == maxPages {
			// Для растеризаторов, не сообщающих общее число страниц заранее, проверяем наличие следующей.
			probeDir := filepath.Join(tmpDir, "probe")
			if os.MkdirAll(probeDir, 0o750) == nil {
				_, probeCnt, _ := renderPDFToPNGDirRange(ctx, pdfPath, probeDir, maxPages+1, maxPages+1, 300)
				if probeCnt > 0 {
					truncated = true
				}
			}
		}
	}

	pages, err := loadAndNormalizeRenderedPages(matches, targetWidth)
	if err != nil {
		return pdfRenderResult{}, err
	}
	totalPages := len(pages)
	if knownTotal > totalPages {
		totalPages = knownTotal
	}
	return pdfRenderResult{
		Pages:      pages,
		TotalPages: totalPages,
		Truncated:  truncated,
	}, nil
}

// renderSpecificPDFPagesToPNGWithWidth растеризует в PNG только заданный список номеров страниц (1-based),
// группируя подряд идущие страницы в диапазоны, чтобы не рендерить уже извлечённые векторные страницы.
func renderSpecificPDFPagesToPNGWithWidth(ctx context.Context, pdfBytes []byte, pageNums []int, maxPages, targetWidth int) (map[int][]byte, int, bool, error) {
	if len(pdfBytes) == 0 || len(pageNums) == 0 {
		return nil, 0, false, nil
	}
	if targetWidth <= 0 {
		targetWidth = defaultPDFRenderWidth
	}

	seen := make(map[int]bool, len(pageNums))
	uniq := make([]int, 0, len(pageNums))
	for _, p := range pageNums {
		if p > 0 && !seen[p] {
			seen[p] = true
			uniq = append(uniq, p)
		}
	}
	sort.Ints(uniq)
	if len(uniq) == 0 {
		return nil, 0, false, nil
	}

	truncated := false
	if maxPages > 0 && len(uniq) > maxPages {
		uniq = uniq[:maxPages]
		truncated = true
	}

	tmpDir, err := os.MkdirTemp("", "onebase-pdfocr-sel-*")
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	pdfPath := filepath.Join(tmpDir, "input.pdf")
	if err := os.WriteFile(pdfPath, pdfBytes, 0o600); err != nil {
		return nil, 0, false, err
	}

	var knownTotal int
	var lastRenderErr error
	for i := 0; i < len(uniq); {
		if ctx.Err() != nil {
			return nil, 0, false, ctx.Err()
		}
		start := uniq[i]
		end := start
		for i+1 < len(uniq) && uniq[i+1] == end+1 && (end-start+1) < defaultPDFRenderBatchSize {
			i++
			end = uniq[i]
		}
		i++

		total, _, rErr := renderPDFToPNGDirRange(ctx, pdfPath, tmpDir, start, end, targetWidth)
		if total > knownTotal {
			knownTotal = total
		}
		if rErr != nil {
			lastRenderErr = rErr
			// При ошибке диапазона пробуем рендерить страницы этого интервала по одной,
			// чтобы сбой одной страницы не отменял остальные страницы.
			if end > start {
				for p := start; p <= end; p++ {
					if ctx.Err() != nil {
						return nil, 0, false, ctx.Err()
					}
					pTot, _, pErr := renderPDFToPNGDirRange(ctx, pdfPath, tmpDir, p, p, targetWidth)
					if pTot > knownTotal {
						knownTotal = pTot
					}
					if pErr != nil {
						lastRenderErr = pErr
					}
				}
			}
		}
	}

	matches, err := filepath.Glob(filepath.Join(tmpDir, "page_*.png"))
	if err != nil {
		return nil, knownTotal, truncated, err
	}
	sortRenderedPagePaths(matches)

	out := make(map[int][]byte, len(matches))
	for _, p := range matches {
		pageNum, ok := extractRenderedPageNumber(p)
		if !ok || !seen[pageNum] {
			continue
		}
		b, readErr := os.ReadFile(p)
		if readErr == nil && len(b) > 0 {
			_, norm := normalizeVisionImageWithLimits("image/png", b, 1200, targetWidth)
			out[pageNum] = norm
		}
	}
	if len(out) == 0 && lastRenderErr != nil {
		return nil, knownTotal, truncated, lastRenderErr
	}
	if knownTotal == 0 {
		knownTotal = len(out)
	}
	return out, knownTotal, truncated, nil
}

func loadAndNormalizeRenderedPages(matches []string, targetWidth int) ([][]byte, error) {
	pages := make([][]byte, 0, len(matches))
	for _, p := range matches {
		b, readErr := os.ReadFile(p)
		if readErr == nil && len(b) > 0 {
			_, norm := normalizeVisionImageWithLimits("image/png", b, 1200, targetWidth)
			pages = append(pages, norm)
		}
	}
	return pages, nil
}

func sortRenderedPagePaths(paths []string) {
	sort.Slice(paths, func(i, j int) bool {
		ni, oki := extractRenderedPageNumber(paths[i])
		nj, okj := extractRenderedPageNumber(paths[j])
		if oki && okj && ni != nj {
			return ni < nj
		}
		return paths[i] < paths[j]
	})
}

func extractRenderedPageNumber(p string) (int, bool) {
	base := filepath.Base(p)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	for _, sep := range []string{"_", "-"} {
		if idx := strings.LastIndex(base, sep); idx >= 0 && idx+1 < len(base) {
			if n, err := strconv.Atoi(base[idx+1:]); err == nil {
				return n, true
			}
		}
	}
	return 0, false
}
