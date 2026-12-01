//go:build !windows

package dococr

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func renderPDFToPNGDirRange(ctx context.Context, pdfPath, outDir string, startPage, endPage, targetWidth int) (totalPages int, rendered int, err error) {
	dpi := 180
	if targetWidth >= slowPDFRenderWidth {
		dpi = 240
	}
	if pdfinfo, err := exec.LookPath("pdfinfo"); err == nil {
		if infoOut, ierr := exec.CommandContext(ctx, pdfinfo, pdfPath).CombinedOutput(); ierr == nil {
			for _, line := range strings.Split(string(infoOut), "\n") {
				if strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "pages:") {
					fields := strings.Fields(line)
					if len(fields) >= 2 {
						if n, convErr := strconv.Atoi(fields[1]); convErr == nil {
							totalPages = n
						}
					}
					break
				}
			}
		}
	}

	if pdftoppm, lookErr := exec.LookPath("pdftoppm"); lookErr == nil {
		prefix := filepath.Join(outDir, "tmp_page")
		cmd := exec.CommandContext(ctx, pdftoppm, "-png", "-r", strconv.Itoa(dpi), "-f", strconv.Itoa(startPage), "-l", strconv.Itoa(endPage), pdfPath, prefix)
		if out, runErr := cmd.CombinedOutput(); runErr == nil {
			matches, _ := filepath.Glob(filepath.Join(outDir, "tmp_page-*.png"))
			sortRenderedPagePaths(matches)
			for i, m := range matches {
				pageNum, ok := extractRenderedPageNumber(m)
				if !ok {
					pageNum = startPage + i
				}
				if renameErr := renameRenderedPage(m, outDir, pageNum); renameErr == nil {
					rendered++
				}
			}
			return totalPages, rendered, nil
		} else {
			err = fmt.Errorf("pdftoppm: %w (%s)", runErr, string(out))
		}
	}

	if mutool, lookErr := exec.LookPath("mutool"); lookErr == nil {
		pageRange := fmt.Sprintf("%d-%d", startPage, endPage)
		batchPrefix := filepath.Join(outDir, fmt.Sprintf("mutool_%d_%%04d.png", startPage))
		cmd := exec.CommandContext(ctx, mutool, "draw", "-F", "png", "-r", strconv.Itoa(dpi), "-o", batchPrefix, pdfPath, pageRange)
		if out, runErr := cmd.CombinedOutput(); runErr != nil {
			return totalPages, 0, fmt.Errorf("mutool: %w (%s)", runErr, string(out))
		}
		matches, _ := filepath.Glob(filepath.Join(outDir, fmt.Sprintf("mutool_%d_*.png", startPage)))
		sortRenderedPagePaths(matches)
		for i, m := range matches {
			if renameErr := renameRenderedPage(m, outDir, startPage+i); renameErr == nil {
				rendered++
			}
		}
		return totalPages, rendered, nil
	}

	if err != nil {
		return totalPages, 0, err
	}
	return totalPages, 0, fmt.Errorf("pdf rasterizer not found (install poppler pdftoppm or mupdf mutool)")
}

func renameRenderedPage(src, outDir string, idx int) error {
	dst := filepath.Join(outDir, fmt.Sprintf("page_%04d.png", idx))
	if src == dst {
		return nil
	}
	return os.Rename(src, dst)
}
