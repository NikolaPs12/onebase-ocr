package pdfimport

import (
	"bytes"
	"testing"

	"github.com/go-pdf/fpdf"
	"github.com/stretchr/testify/require"
)

func TestExtractTextBytes_VectorAndEmpty(t *testing.T) {
	p1 := fpdf.New("P", "mm", "A4", "")
	p1.SetFont("Helvetica", "", 12)
	p1.AddPage()
	p1.Cell(40, 10, "Invoice 123")
	p1.AddPage()
	var buf1 bytes.Buffer
	require.NoError(t, p1.Output(&buf1))

	res, err := ExtractTextBytes(buf1.Bytes())
	require.NoError(t, err)
	require.True(t, res.HasText)
	require.Equal(t, 2, res.PageCount)
	require.Contains(t, res.Pages[0], "Invoice")
	require.Equal(t, "", res.Pages[1])

	// Empty PDF without text layer → ErrNoTextLayer.
	p2 := fpdf.New("P", "mm", "A4", "")
	p2.AddPage()
	var buf2 bytes.Buffer
	require.NoError(t, p2.Output(&buf2))

	res2, err2 := ExtractTextBytes(buf2.Bytes())
	require.ErrorIs(t, err2, ErrNoTextLayer)
	require.False(t, res2.HasText)
	require.Equal(t, 1, res2.PageCount)
}
