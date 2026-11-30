//go:build windows

package dococr

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

const winrtPDFScript = `param($inPdf, $outDir, $maxPages)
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
$n = [Math]::Min([int]$pdf.PageCount, [int]$maxPages)
for ($i = 0; $i -lt $n; $i++) {
  $page = $pdf.GetPage($i)
  $opts = New-Object Windows.Data.Pdf.PdfPageRenderOptions
  $opts.DestinationWidth = 1800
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

func renderPDFToPNGDir(ctx context.Context, pdfPath, outDir string, maxPages int) error {
	psPath := filepath.Join(outDir, "render.ps1")
	if err := os.WriteFile(psPath, []byte(winrtPDFScript), 0o600); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass",
		"-File", psPath, pdfPath, outDir, fmt.Sprintf("%d", maxPages))
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("winrt pdf render: %w (%s)", err, string(out))
	}
	return nil
}
