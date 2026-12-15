package pdfimport

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"

	"github.com/go-pdf/fpdf"
	"github.com/stretchr/testify/require"
)

func TestExtractTextBytes_AcceptsPDFBetween11And20MB(t *testing.T) {
	require.Equal(t, 25<<20, MaxFileSize)

	// Генерируем реалистичный крупный PDF (> 11 МБ): векторизованный текст на стр. 1 +
	// несжатое/слабосжимаемое JPEG-изображение скана на стр. 2 (~13–14 МБ), без миллионов текстовых глифов.
	const w, h = 2600, 2600
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	var state uint32 = 0x12345678
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			state ^= state << 13
			state ^= state >> 17
			state ^= state << 5
			img.SetRGBA(x, y, color.RGBA{
				R: uint8(state),
				G: uint8(state >> 8),
				B: uint8(state >> 16),
				A: 255,
			})
		}
	}
	var jpgBuf bytes.Buffer
	require.NoError(t, jpeg.Encode(&jpgBuf, img, &jpeg.Options{Quality: 100}))
	require.Greater(t, jpgBuf.Len(), 11<<20, "JPEG payload should exceed 11 MB")

	pdfBig := fpdf.New("P", "mm", "A4", "")
	pdfBig.AddPage()
	pdfBig.SetFont("Helvetica", "", 10)
	pdfBig.Cell(0, 8, "Invoice No 777 from 01.06.2026 Total 1200.00")
	pdfBig.AddPage()
	pdfBig.RegisterImageOptionsReader("scan.jpg", fpdf.ImageOptions{ImageType: "JPG"}, bytes.NewReader(jpgBuf.Bytes()))
	pdfBig.ImageOptions("scan.jpg", 0, 0, 210, 297, false, fpdf.ImageOptions{ImageType: "JPG"}, 0, "")

	var bigBuf bytes.Buffer
	require.NoError(t, pdfBig.Output(&bigBuf))
	require.Greater(t, bigBuf.Len(), 11<<20, "PDF should exceed 11 MB")
	require.Less(t, bigBuf.Len(), 24<<20)

	txt, err := ExtractTextBytes(bigBuf.Bytes())
	require.NoError(t, err)
	require.True(t, txt.HasText)
	require.Contains(t, txt.Pages[0], "Invoice")
}

func TestFormatPageWords_InsertsTabOnWideGap(t *testing.T) {
	words := []word{
		{X0: 10, X1: 40, Y: 100, FontSize: 10, S: "Name"},
		{X0: 44, X1: 65, Y: 100, FontSize: 10, S: "A"},
		{X0: 150, X1: 180, Y: 100, FontSize: 10, S: "100.00"},
	}
	formatted := formatPageWords(words)
	require.Equal(t, "Name A\t100.00", formatted)
}
