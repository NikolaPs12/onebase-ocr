//go:build windows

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

const winrtPDFScript = `param($inPdf, $outDir, $startPage, $endPage, $destWidth)
Add-Type -AssemblyName System.Runtime.WindowsRuntime
$asTaskGeneric = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object { $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncOperation` + "`" + `1' })[0]
function Await($WinRtTask, $ResultType) {
  $m = $asTaskGeneric.MakeGenericMethod($ResultType)
  $t = $m.Invoke($null, @($WinRtTask))
  $t.Wait(-1) | Out-Null
  $t.Result
}
$asTaskAction = ([System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object { $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1 -and $_.GetParameters()[0].ParameterType.Name -eq 'IAsyncAction' })[0]
function AwaitAction($WinRtTask) {
  $t = $asTaskAction.Invoke($null, @($WinRtTask))
  $t.Wait(-1) | Out-Null
}
[Windows.Storage.StorageFile, Windows.Storage, ContentType=WindowsRuntime] | Out-Null
[Windows.Data.Pdf.PdfDocument, Windows.Data.Pdf, ContentType=WindowsRuntime] | Out-Null
$file = Await ([Windows.Storage.StorageFile]::GetFileFromPathAsync($inPdf)) ([Windows.Storage.StorageFile])
$pdf = Await ([Windows.Data.Pdf.PdfDocument]::LoadFromFileAsync($file)) ([Windows.Data.Pdf.PdfDocument])
$total = [int]$pdf.PageCount
Set-Content -Path (Join-Path $outDir "page_count.txt") -Value $total -NoNewline
$s = [Math]::Max(1, [int]$startPage)
$e = if ([int]$endPage -le 0) { $total } else { [Math]::Min($total, [int]$endPage) }
$w = if ([int]$destWidth -le 0) { 1800 } else { [int]$destWidth }
for ($i = $s - 1; $i -lt $e; $i++) {
  $page = $pdf.GetPage($i)
  $opts = New-Object Windows.Data.Pdf.PdfPageRenderOptions
  $opts.DestinationWidth = $w
  $outPath = Join-Path $outDir ("page_" + ("{0:D4}" -f ($i + 1)) + ".png")
  $outStream = [System.IO.File]::Open($outPath, [System.IO.FileMode]::Create, [System.IO.FileAccess]::ReadWrite)
  $ras = [System.IO.WindowsRuntimeStreamExtensions]::AsRandomAccessStream($outStream)
  AwaitAction ($page.RenderToStreamAsync($ras, $opts))
  $ras.Dispose()
  $outStream.Dispose()
  $page.Dispose()
}
[Environment]::Exit(0)
`

func renderPDFToPNGDirRange(ctx context.Context, pdfPath, outDir string, startPage, endPage, targetWidth int) (totalPages int, rendered int, err error) {
	psPath := filepath.Join(outDir, "render.ps1")
	if _, statErr := os.Stat(psPath); os.IsNotExist(statErr) {
		if err := os.WriteFile(psPath, []byte(winrtPDFScript), 0o600); err != nil {
			return 0, 0, err
		}
	}
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-File", psPath, pdfPath, outDir, fmt.Sprintf("%d", startPage), fmt.Sprintf("%d", endPage), fmt.Sprintf("%d", targetWidth))
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0, 0, fmt.Errorf("winrt pdf render: %w (%s)", err, string(out))
	}
	if rawCnt, readErr := os.ReadFile(filepath.Join(outDir, "page_count.txt")); readErr == nil {
		if n, convErr := strconv.Atoi(strings.TrimSpace(string(rawCnt))); convErr == nil {
			totalPages = n
		}
	}
	for p := startPage; p <= endPage; p++ {
		if _, statErr := os.Stat(filepath.Join(outDir, fmt.Sprintf("page_%04d.png", p))); statErr == nil {
			rendered++
		}
	}
	return totalPages, rendered, nil
}
