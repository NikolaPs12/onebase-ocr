package pdfimport

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"

	pdf "github.com/ivantit66/onebase/internal/pdfimport/pdfparse"
)

// ExtractedText содержит текстовый слой PDF, разбитый по страницам.
type ExtractedText struct {
	PageCount int
	Pages     []string
	HasText   bool
}

// ExtractTextBytes извлекает текстовый слой из PDF в памяти.
// Если текстового слоя нет ни на одной странице, возвращает ExtractedText с
// заполненным PageCount и ошибку ErrNoTextLayer.
func ExtractTextBytes(data []byte) (ExtractedText, error) {
	return ExtractText(bytes.NewReader(data), int64(len(data)))
}

// ExtractText извлекает текстовый слой из PDF с защитой от паник парсера,
// таймаутом и лимитом размера файла.
func ExtractText(r io.ReaderAt, size int64) (ExtractedText, error) {
	if size > MaxFileSize {
		return ExtractedText{}, ErrFileTooLarge
	}
	if size <= 0 {
		return ExtractedText{}, ErrParse
	}

	ctx, cancel := context.WithTimeout(context.Background(), importTimeout)
	defer cancel()

	type result struct {
		res ExtractedText
		err error
	}
	ch := make(chan result, 1)

	go func() {
		res, err := safeExtractText(r, size)
		ch <- result{res, err}
	}()

	select {
	case <-ctx.Done():
		return ExtractedText{}, fmt.Errorf("разбор PDF превысил таймаут %s", importTimeout)
	case out := <-ch:
		return out.res, out.err
	}
}

func safeExtractText(r io.ReaderAt, size int64) (res ExtractedText, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			res = ExtractedText{}
			err = fmt.Errorf("%w: %v", ErrParse, rec)
		}
	}()

	reader, perr := pdf.NewReader(r, size)
	if perr != nil {
		return ExtractedText{}, fmt.Errorf("%w: %v", ErrParse, perr)
	}

	n := reader.NumPage()
	if n <= 0 {
		return ExtractedText{}, ErrParse
	}

	res.PageCount = n
	res.Pages = make([]string, 0, n)

	for page := 1; page <= n; page++ {
		runs, eerr := extractTextRuns(reader, page)
		if eerr != nil {
			return ExtractedText{}, eerr
		}
		if len(runs) > 0 {
			res.HasText = true
		}
		res.Pages = append(res.Pages, formatPageWords(clusterWords(runs)))
	}

	if !res.HasText {
		return res, ErrNoTextLayer
	}
	return res, nil
}

func extractTextRuns(r *pdf.Reader, pageNum int) ([]textRun, error) {
	p := r.Page(pageNum)
	if p.V.IsNull() {
		return nil, errPageNotFound
	}
	content := p.Content()
	out := make([]textRun, 0, len(content.Text))
	for _, t := range content.Text {
		if t.S == "" {
			continue
		}
		if len(out) >= maxRuns {
			break
		}
		bold, italic := fontFlags(t.Font)
		out = append(out, textRun{
			X:        t.X,
			Y:        t.Y,
			W:        t.W,
			FontSize: t.FontSize,
			Font:     t.Font,
			Bold:     bold,
			Italic:   italic,
			S:        t.S,
		})
	}
	return out, nil
}

// formatPageWords собирает слова страницы в читаемый текст построчно (сверху вниз,
// слева направо). Координата Y в PDF направлена снизу вверх.
func formatPageWords(words []word) string {
	if len(words) == 0 {
		return ""
	}
	sorted := make([]word, len(words))
	copy(sorted, words)
	sort.SliceStable(sorted, func(i, j int) bool {
		tol := math.Max(sorted[i].FontSize, sorted[j].FontSize) * 0.45
		if tol < 3 {
			tol = 3
		}
		if math.Abs(sorted[i].Y-sorted[j].Y) > tol {
			return sorted[i].Y > sorted[j].Y
		}
		return sorted[i].X0 < sorted[j].X0
	})

	var sb strings.Builder
	prev := sorted[0]
	for i, w := range sorted {
		tol := math.Max(w.FontSize, prev.FontSize) * 0.45
		if tol < 3 {
			tol = 3
		}
		if i > 0 {
			if math.Abs(w.Y-prev.Y) > tol {
				sb.WriteByte('\n')
			} else {
				gap := w.X0 - prev.X1
				tabThresh := math.Max(w.FontSize, prev.FontSize) * 1.5
				if tabThresh < 10 {
					tabThresh = 10
				}
				if gap > tabThresh {
					sb.WriteByte('\t')
				} else {
					sb.WriteByte(' ')
				}
			}
		}
		sb.WriteString(w.S)
		prev = w
	}
	return strings.TrimSpace(sb.String())
}
