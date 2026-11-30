#!/bin/bash
set -e
cd "$(dirname "$0")"

echo "=== onebase build ==="
echo ""

echo "[1/2] onebase  (CLI + сервер)..."
CGO_ENABLED=0 go build -ldflags="-s -w" -o onebase ./cmd/onebase
echo "    OK"

echo ""
echo "[2/2] onebase-ocr  (автономный OCR/Vision -> Excel)..."
CGO_ENABLED=0 go build -ldflags="-s -w" -o onebase-ocr ./cmd/onebase-ocr
echo "    OK"

echo ""
echo "Готово!"
echo "  ./onebase start  — запустит сервер и откроет в браузере."
echo "  ./onebase-ocr    — запустит распознавание документов в Excel."
