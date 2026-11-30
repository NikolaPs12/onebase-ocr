//go:build !windows

package dococr

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
)

func renderPDFToPNGDir(ctx context.Context, pdfPath, outDir string, maxPages int) error {
	if pdftoppm, err := exec.LookPath("pdftoppm"); err == nil {
		prefix := filepath.Join(outDir, "page")
		cmd := exec.CommandContext(ctx, pdftoppm, "-png", "-r", "180", "-f", "1", "-l", fmt.Sprintf("%d", maxPages), pdfPath, prefix)
		if out, err := cmd.CombinedOutput(); err == nil {
			matches, _ := filepath.Glob(filepath.Join(outDir, "page-*.png"))
			for i, m := range matches {
				_ = renameRenderedPage(m, outDir, i+1)
			}
			return nil
		} else {
			return fmt.Errorf("pdftoppm: %w (%s)", err, string(out))
		}
	}
	if mutool, err := exec.LookPath("mutool"); err == nil {
		outPattern := filepath.Join(outDir, "page_%04d.png")
		cmd := exec.CommandContext(ctx, mutool, "draw", "-F", "png", "-r", "180", "-o", outPattern, pdfPath, fmt.Sprintf("1-%d", maxPages))
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("mutool: %w (%s)", err, string(out))
		}
		return nil
	}
	return fmt.Errorf("pdf rasterizer not found (install poppler pdftoppm or mupdf mutool)")
}

func renameRenderedPage(src, outDir string, idx int) error {
	dst := filepath.Join(outDir, fmt.Sprintf("page_%04d.png", idx))
	if src == dst {
		return nil
	}
	return exec.Command("mv", src, dst).Run()
}
