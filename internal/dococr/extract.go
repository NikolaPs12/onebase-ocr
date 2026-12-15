package dococr

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"fmt"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/xuri/excelize/v2"
	"golang.org/x/text/encoding/charmap"
)

// detectImageOrPDFMIME определяет MIME-тип растрового изображения или PDF по расширению и сигнатуре байтов.
func detectImageOrPDFMIME(filename string, data []byte) string {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	case ".bmp":
		return "image/bmp"
	case ".tif", ".tiff":
		return "image/tiff"
	case ".heic":
		return "image/heic"
	case ".heif":
		return "image/heif"
	case ".avif":
		return "image/avif"
	case ".pdf":
		return "application/pdf"
	}
	if len(data) >= 5 && bytes.HasPrefix(data, []byte("%PDF-")) {
		return "application/pdf"
	}
	if len(data) > 0 {
		detected := http.DetectContentType(data)
		if strings.HasPrefix(detected, "image/") {
			return detected
		}
	}
	return ""
}

const (
	maxVisionImagePixels int64 = 40_000_000
	maxVisionImageDim    int   = 20_000
)

// normalizeVisionImage преобразует GIF/BMP в PNG, мягко масштабирует слишком мелкие
// сканы (менее 1200px по длинной стороне) и аккуратно уменьшает слишком крупные
// изображения без потери штрихов мелкого шрифта.
func normalizeVisionImage(mime string, data []byte) (string, []byte) {
	outMIME, outData, err := normalizeVisionImageChecked(mime, data, 1200, 1800)
	if err != nil {
		return mime, data
	}
	return outMIME, outData
}

func normalizeVisionImageWithLimits(mime string, data []byte, minTargetDim, maxDim int) (string, []byte) {
	outMIME, outData, err := normalizeVisionImageChecked(mime, data, minTargetDim, maxDim)
	if err != nil {
		return mime, data
	}
	return outMIME, outData
}

func normalizeVisionImageChecked(mime string, data []byte, minTargetDim, maxDim int) (string, []byte, error) {
	switch mime {
	case "image/tiff", "image/heic", "image/heif", "image/avif":
		return "", nil, fmt.Errorf("формат изображения %s не поддерживается Vision API — конвертируйте файл в PNG или JPEG", mime)
	case "image/webp":
		if w, h, ok := parseWebPDimensions(data); ok {
			if err := checkImageBounds(w, h); err != nil {
				return "", nil, err
			}
		}
		return mime, data, nil
	case "image/bmp":
		bmpImg, bmpErr := decodeSafeBMP(data)
		if bmpErr != nil {
			return "", nil, fmt.Errorf("не удалось декодировать BMP для Vision API (используйте несжатый 24/32-bit BMP, PNG или JPEG): %w", bmpErr)
		}
		return encodeResizedPNG(bmpImg, "image/png", data, true, minTargetDim, maxDim)
	}

	// Сначала проверяем IHDR напрямую (защита от бомб даже с усечённым CRC), затем DecodeConfig.
	if mime == "image/png" {
		if w, h, ok := parsePNGDimensions(data); ok {
			if err := checkImageBounds(w, h); err != nil {
				return "", nil, err
			}
		}
	}
	// Сначала читаем только заголовок изображения, чтобы защититься от decompression-bomb.
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return mime, data, nil
	}
	if err := checkImageBounds(cfg.Width, cfg.Height); err != nil {
		return "", nil, err
	}

	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return mime, data, nil
	}
	forcePNG := mime == "image/gif" || format == "gif"
	return encodeResizedPNG(img, mime, data, forcePNG, minTargetDim, maxDim)
}

func checkImageBounds(w, h int) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("некорректные размеры изображения: %dx%d", w, h)
	}
	if w > maxVisionImageDim || h > maxVisionImageDim || int64(w)*int64(h) > maxVisionImagePixels {
		return fmt.Errorf("разрешение изображения %dx%d превышает допустимый лимит 40 МП", w, h)
	}
	return nil
}

func encodeResizedPNG(img image.Image, origMIME string, origData []byte, forcePNG bool, minTargetDim, maxDim int) (string, []byte, error) {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	const minUpscaleSource = 200
	resized := false
	longSide := w
	if h > longSide {
		longSide = h
	}

	if w > maxDim || h > maxDim {
		var nw, nh int
		if w >= h {
			nw = maxDim
			nh = h * maxDim / w
		} else {
			nh = maxDim
			nw = w * maxDim / h
		}
		if nw > 0 && nh > 0 {
			img = resizeImageArea(img, nw, nh)
			resized = true
		}
	} else if longSide < minTargetDim && w >= minUpscaleSource && h >= minUpscaleSource {
		scale := float64(minTargetDim) / float64(longSide)
		if scale > 2.0 {
			scale = 2.0
		}
		nw := int(float64(w)*scale + 0.5)
		nh := int(float64(h)*scale + 0.5)
		if nw > w && nh > h {
			img = resizeImageBilinear(img, nw, nh)
			resized = true
		}
	}

	// Для изменённых изображений и GIF/BMP всегда отдаём PNG без потерь (без JPEG-артефактов вокруг букв).
	if resized || forcePNG {
		var out bytes.Buffer
		if err := png.Encode(&out, img); err == nil {
			return "image/png", out.Bytes(), nil
		}
	}
	return origMIME, origData, nil
}

func parsePNGDimensions(data []byte) (int, int, bool) {
	if len(data) < 24 || string(data[:8]) != "\x89PNG\r\n\x1a\n" || string(data[12:16]) != "IHDR" {
		return 0, 0, false
	}
	w := binary.BigEndian.Uint32(data[16:20])
	h := binary.BigEndian.Uint32(data[20:24])
	if w > 0x7fffffff || h > 0x7fffffff {
		return maxVisionImageDim + 1, maxVisionImageDim + 1, true
	}
	return int(w), int(h), true
}

func parseWebPDimensions(data []byte) (int, int, bool) {
	if len(data) < 30 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return 0, 0, false
	}
	chunk := string(data[12:16])
	switch chunk {
	case "VP8X":
		if len(data) >= 30 {
			w := 1 + int(data[24]) | (int(data[25]) << 8) | (int(data[26]) << 16)
			h := 1 + int(data[27]) | (int(data[28]) << 8) | (int(data[29]) << 16)
			return w, h, true
		}
	case "VP8 ":
		if len(data) >= 30 && data[23] == 0x9d && data[24] == 0x01 && data[25] == 0x2a {
			w := int(binary.LittleEndian.Uint16(data[26:28])) & 0x3fff
			h := int(binary.LittleEndian.Uint16(data[28:30])) & 0x3fff
			return w, h, true
		}
	case "VP8L":
		if len(data) >= 25 && data[20] == 0x2f {
			bits := binary.LittleEndian.Uint32(data[21:25])
			w := int(bits&0x3fff) + 1
			h := int((bits>>14)&0x3fff) + 1
			return w, h, true
		}
	}
	return 0, 0, false
}

func decodeSafeBMP(data []byte) (image.Image, error) {
	if len(data) < 54 || data[0] != 'B' || data[1] != 'M' {
		return nil, fmt.Errorf("некорректный заголовок BMP")
	}
	pixelOffset := int(binary.LittleEndian.Uint32(data[10:14]))
	dibSize := binary.LittleEndian.Uint32(data[14:18])
	if dibSize < 40 || len(data) < 14+int(dibSize) {
		return nil, fmt.Errorf("неподдерживаемый формат DIB заголовка BMP (%d)", dibSize)
	}
	w := int(int32(binary.LittleEndian.Uint32(data[18:22])))
	rawH := int(int32(binary.LittleEndian.Uint32(data[22:26])))
	topDown := false
	h := rawH
	if h < 0 {
		topDown = true
		h = -h
	}
	if err := checkImageBounds(w, h); err != nil {
		return nil, err
	}
	bpp := int(binary.LittleEndian.Uint16(data[28:30]))
	compression := binary.LittleEndian.Uint32(data[30:34])
	if compression != 0 || (bpp != 24 && bpp != 32) {
		return nil, fmt.Errorf("поддерживается только несжатый BMP 24/32 bpp (bpp=%d, compression=%d)", bpp, compression)
	}
	bytesPerPixel := bpp / 8
	rowStride := ((w * bpp) + 31) / 32 * 4
	if pixelOffset < 54 || pixelOffset+rowStride*h > len(data) {
		return nil, fmt.Errorf("повреждённый размер пиксельных данных BMP")
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	for row := 0; row < h; row++ {
		y := h - 1 - row
		if topDown {
			y = row
		}
		srcRow := data[pixelOffset+row*rowStride : pixelOffset+(row+1)*rowStride]
		for x := 0; x < w; x++ {
			off := x * bytesPerPixel
			b := srcRow[off]
			g := srcRow[off+1]
			r := srcRow[off+2]
			a := uint8(255)
			if bytesPerPixel == 4 && srcRow[off+3] != 0 {
				a = srcRow[off+3]
			}
			dst.SetRGBA(x, y, color.RGBA{R: r, G: g, B: b, A: a})
		}
	}
	return dst, nil
}

// resizeImageArea выполняет усредняющее уменьшение (box/area filter),
// сохраняя чёткость тонких штрихов мелкого текста и линий таблиц.
func resizeImageArea(src image.Image, nw, nh int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		y0 := sb.Min.Y + y*sh/nh
		y1 := sb.Min.Y + (y+1)*sh/nh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		if y1 > sb.Max.Y {
			y1 = sb.Max.Y
		}
		for x := 0; x < nw; x++ {
			x0 := sb.Min.X + x*sw/nw
			x1 := sb.Min.X + (x+1)*sw/nw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			if x1 > sb.Max.X {
				x1 = sb.Max.X
			}
			var rSum, gSum, bSum, aSum uint64
			var cnt uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					r, g, b, a := src.At(sx, sy).RGBA()
					rSum += uint64(r)
					gSum += uint64(g)
					bSum += uint64(b)
					aSum += uint64(a)
					cnt++
				}
			}
			if cnt == 0 {
				cnt = 1
			}
			dst.SetRGBA(x, y, color.RGBA{
				R: uint8((rSum / cnt) >> 8),
				G: uint8((gSum / cnt) >> 8),
				B: uint8((bSum / cnt) >> 8),
				A: uint8((aSum / cnt) >> 8),
			})
		}
	}
	return dst
}

// resizeImageBilinear выполняет билинейное увеличение для некрупных изображений.
func resizeImageBilinear(src image.Image, nw, nh int) *image.RGBA {
	sb := src.Bounds()
	sw, sh := sb.Dx(), sb.Dy()
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	xRatio := float64(sw-1) / float64(maxInt(nw-1, 1))
	yRatio := float64(sh-1) / float64(maxInt(nh-1, 1))
	for y := 0; y < nh; y++ {
		fy := float64(y) * yRatio
		y0 := int(fy)
		y1 := y0 + 1
		if y1 >= sh {
			y1 = sh - 1
		}
		wy := fy - float64(y0)
		for x := 0; x < nw; x++ {
			fx := float64(x) * xRatio
			x0 := int(fx)
			x1 := x0 + 1
			if x1 >= sw {
				x1 = sw - 1
			}
			wx := fx - float64(x0)

			r00, g00, b00, a00 := src.At(sb.Min.X+x0, sb.Min.Y+y0).RGBA()
			r10, g10, b10, a10 := src.At(sb.Min.X+x1, sb.Min.Y+y0).RGBA()
			r01, g01, b01, a01 := src.At(sb.Min.X+x0, sb.Min.Y+y1).RGBA()
			r11, g11, b11, a11 := src.At(sb.Min.X+x1, sb.Min.Y+y1).RGBA()

			lerp := func(c00, c10, c01, c11 uint32) uint8 {
				top := float64(c00)*(1-wx) + float64(c10)*wx
				bot := float64(c01)*(1-wx) + float64(c11)*wx
				v := top*(1-wy) + bot*wy
				return uint8(uint32(v+0.5) >> 8)
			}
			dst.SetRGBA(x, y, color.RGBA{
				R: lerp(r00, r10, r01, r11),
				G: lerp(g00, g10, g01, g11),
				B: lerp(b00, b10, b01, b11),
				A: lerp(a00, a10, a01, a11),
			})
		}
	}
	return dst
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// cropImageBandPNG вырезает горизонтальную полосу изображения (yStartFrac..yEndFrac от высоты)
// и при необходимости масштабирует её до комфортного для OCR разрешения (PNG).
func cropImageBandPNG(data []byte, yStartFrac, yEndFrac float64, minTargetDim int) ([]byte, bool) {
	if minTargetDim <= 0 {
		minTargetDim = 1200
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || checkImageBounds(cfg.Width, cfg.Height) != nil {
		return nil, false
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, false
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 100 || h < 100 {
		return nil, false
	}
	y0 := b.Min.Y + int(float64(h)*yStartFrac)
	y1 := b.Min.Y + int(float64(h)*yEndFrac)
	if y0 < b.Min.Y {
		y0 = b.Min.Y
	}
	if y1 > b.Max.Y {
		y1 = b.Max.Y
	}
	if y1-y0 < 40 {
		return nil, false
	}
	cw, ch := w, y1-y0
	cropped := image.NewRGBA(image.Rect(0, 0, cw, ch))
	for y := 0; y < ch; y++ {
		for x := 0; x < cw; x++ {
			cropped.Set(x, y, img.At(b.Min.X+x, y0+y))
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, cropped); err != nil {
		return nil, false
	}
	_, normalized := normalizeVisionImageWithLimits("image/png", out.Bytes(), minTargetDim, 2200)
	return normalized, true
}

// extractDocumentPages извлекает текст из табличных, офисных и текстовых файлов
// (.xlsx, .xlsm, .docx, .odt, .rtf, .txt, .csv, .json, .xml, .html и любых текстовых данных).
func extractDocumentPages(filename string, data []byte) ([]string, bool, error) {
	if len(data) == 0 {
		return nil, false, nil
	}

	// 1. ZIP-контейнеры (XLSX, DOCX, ODT) — проверяем по сигнатуре, даже если расширение нестандартное.
	if len(data) >= 4 && bytes.HasPrefix(data, []byte("PK\x03\x04")) {
		zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
		if err == nil {
			if hasZipEntry(zr, "xl/workbook.xml") {
				pages, xErr := extractXLSXPages(data)
				return pages, true, xErr
			}
			if hasZipEntry(zr, "word/document.xml") {
				text, dErr := extractZipXMLText(zr, "word/document.xml", "p", "tr")
				return wrapPages(text), true, dErr
			}
			if hasZipEntry(zr, "content.xml") {
				text, oErr := extractZipXMLText(zr, "content.xml", "p", "table-row")
				return wrapPages(text), true, oErr
			}
		}
	}

	ext := strings.ToLower(filepath.Ext(filename))

	// 2. Явный Excel (.xlsx / .xlsm) на случай нестандартного заголовка.
	if ext == ".xlsx" || ext == ".xlsm" || ext == ".xltx" || ext == ".xltm" {
		pages, err := extractXLSXPages(data)
		return pages, true, err
	}

	// 3. RTF
	if ext == ".rtf" || bytes.HasPrefix(bytes.TrimSpace(data), []byte(`{\rtf`)) {
		text := stripRTF(decodeTextBytes(data))
		return wrapPages(text), true, nil
	}

	// 4. Текстовые и структурированные форматы или любой файл с читаемым текстом
	// (в т.ч. .xls, сохранённый 1С как HTML/XML).
	if isKnownTextExt(ext) || looksLikeText(data) {
		text := decodeTextBytes(data)
		return wrapPages(text), true, nil
	}

	return nil, false, nil
}

func isKnownTextExt(ext string) bool {
	switch ext {
	case ".txt", ".csv", ".tsv", ".json", ".xml", ".html", ".htm", ".md",
		".log", ".yml", ".yaml", ".eml", ".svg", ".ini", ".conf", ".sql",
		".1c", ".os", ".css", ".js", ".ts", ".py", ".go":
		return true
	}
	return false
}

func hasZipEntry(zr *zip.Reader, name string) bool {
	for _, f := range zr.File {
		if f.Name == name {
			return true
		}
	}
	return false
}

func extractXLSXPages(data []byte) ([]string, error) {
	f, err := excelize.OpenReader(bytes.NewReader(data), excelize.Options{
		UnzipSizeLimit:    MaxFileSize,
		UnzipXMLSizeLimit: MaxFileSize,
	})
	if err != nil {
		return nil, fmt.Errorf("чтение Excel: %w", err)
	}
	defer func() { _ = f.Close() }()

	var pages []string
	for _, sheet := range f.GetSheetList() {
		rows, err := f.GetRows(sheet)
		if err != nil {
			continue
		}
		var sb strings.Builder
		sb.WriteString("=== Лист: ")
		sb.WriteString(sheet)
		sb.WriteString(" ===\n")
		hasData := false
		for _, row := range rows {
			line := strings.TrimSpace(strings.Join(row, "\t"))
			if line == "" {
				continue
			}
			hasData = true
			sb.WriteString(line)
			sb.WriteByte('\n')
		}
		if hasData {
			pages = append(pages, sb.String())
		}
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("книга Excel не содержит текстовых данных")
	}
	return pages, nil
}

func extractZipXMLText(zr *zip.Reader, entryName, paraLocal, rowLocal string) (string, error) {
	for _, f := range zr.File {
		if f.Name != entryName {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		raw, err := io.ReadAll(io.LimitReader(rc, MaxFileSize))
		_ = rc.Close()
		if err != nil {
			return "", err
		}

		dec := xml.NewDecoder(bytes.NewReader(raw))
		var sb strings.Builder
		for {
			tok, err := dec.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", err
			}
			switch t := tok.(type) {
			case xml.CharData:
				sb.Write(t)
			case xml.StartElement:
				if t.Name.Local == "tab" {
					sb.WriteByte('\t')
				} else if t.Name.Local == "br" {
					sb.WriteByte('\n')
				}
			case xml.EndElement:
				if t.Name.Local == paraLocal || t.Name.Local == rowLocal {
					sb.WriteByte('\n')
				} else if t.Name.Local == "tc" || t.Name.Local == "table-cell" {
					sb.WriteByte('\t')
				}
			}
		}
		return strings.TrimSpace(sb.String()), nil
	}
	return "", fmt.Errorf("не найден %s в архиве", entryName)
}

func looksLikeText(data []byte) bool {
	sample := data
	if len(sample) > 8192 {
		sample = sample[:8192]
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return false
	}
	if utf8.Valid(sample) {
		return true
	}
	// Проверяем на однобайтную кодировку (Windows-1251): считаем долю управляющих байтов.
	ctrl := 0
	for _, b := range sample {
		if b < 0x20 && b != '\n' && b != '\r' && b != '\t' {
			ctrl++
		}
	}
	return ctrl*20 <= len(sample)
}

func decodeTextBytes(data []byte) string {
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}) // UTF-8 BOM
	if utf8.Valid(data) {
		return string(data)
	}
	if decoded, err := charmap.Windows1251.NewDecoder().Bytes(data); err == nil {
		return string(decoded)
	}
	return string(data)
}

func wrapPages(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	return []string{text}
}

// stripRTF извлекает читаемый текст из RTF-документа без внешних зависимостей.
func stripRTF(src string) string {
	var out strings.Builder
	depth := 0
	skipDepth := 0
	n := len(src)

	for i := 0; i < n; i++ {
		ch := src[i]
		switch ch {
		case '{':
			depth++
			if skipDepth == 0 {
				rest := src[i+1:]
				for _, grp := range []string{`\fonttbl`, `\colortbl`, `\stylesheet`, `\info`, `\pict`, `\object`, `\*`} {
					if strings.HasPrefix(rest, grp) {
						skipDepth = depth
						break
					}
				}
			}
		case '}':
			if skipDepth == depth {
				skipDepth = 0
			}
			if depth > 0 {
				depth--
			}
		case '\\':
			if i+1 >= n {
				break
			}
			next := src[i+1]
			if next == '\\' || next == '{' || next == '}' {
				if skipDepth == 0 {
					out.WriteByte(next)
				}
				i++
				continue
			}
			if next == '\'' && i+3 < n {
				if v, err := strconv.ParseUint(src[i+2:i+4], 16, 8); err == nil && skipDepth == 0 {
					if b, err := charmap.Windows1251.NewDecoder().Bytes([]byte{byte(v)}); err == nil {
						out.Write(b)
					}
				}
				i += 3
				continue
			}
			j := i + 1
			for j < n && ((src[j] >= 'a' && src[j] <= 'z') || (src[j] >= 'A' && src[j] <= 'Z')) {
				j++
			}
			word := src[i+1 : j]
			neg := false
			if j < n && src[j] == '-' {
				neg = true
				j++
			}
			numStart := j
			for j < n && src[j] >= '0' && src[j] <= '9' {
				j++
			}
			if word == "u" && numStart < j && skipDepth == 0 {
				if code, err := strconv.Atoi(src[numStart:j]); err == nil {
					if neg {
						code = -code
					}
					if code < 0 {
						code += 65536
					}
					out.WriteRune(rune(code))
				}
				if j < n && src[j] == '?' {
					j++
				}
			} else if (word == "par" || word == "line") && skipDepth == 0 {
				out.WriteByte('\n')
			} else if word == "tab" && skipDepth == 0 {
				out.WriteByte('\t')
			}
			if j < n && src[j] == ' ' {
				j++
			}
			i = j - 1
		case '\r', '\n':
			// В RTF переводы строк в исходнике игнорируются.
		default:
			if skipDepth == 0 {
				out.WriteByte(ch)
			}
		}
	}
	return strings.TrimSpace(out.String())
}
