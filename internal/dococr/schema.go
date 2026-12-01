// Package dococr реализует OCR-подсистему распознавания первичных бухгалтерских
// документов (сканы PNG/JPEG/WEBP и PDF) через Vision/Text LLM и их выгрузку в
// структурированный Excel (.xlsx) с бухгалтерской и арифметической сверкой.
//
// Пакет не зависит от HTTP/UI и CGo и переиспользует internal/llm,
// internal/pdfimport и github.com/xuri/excelize/v2.
package dococr

import (
	"github.com/shopspring/decimal"
)

// DocType — тип первичного бухгалтерского документа.
type DocType string

const (
	DocTypeUPD            DocType = "УПД"
	DocTypeTORG12         DocType = "ТОРГ-12"
	DocTypeInvoiceVAT     DocType = "СчетФактура"
	DocTypeInvoice        DocType = "СчетНаОплату"
	DocTypeAct            DocType = "Акт"
	DocTypePaymentOrder   DocType = "ПлатежноеПоручение"
	DocTypeCashReceipt    DocType = "КассовыйЧек"
	DocTypeOther          DocType = "Прочий"
)

// WarningSeverity — уровень критичности замечания при сверке.
type WarningSeverity string

const (
	SeverityError WarningSeverity = "error"
	SeverityWarn  WarningSeverity = "warn"
	SeverityInfo  WarningSeverity = "info"
)

// ValidationStatus — итоговый статус бухгалтерской сверки документа.
type ValidationStatus string

const (
	StatusOK       ValidationStatus = "ok"
	StatusWarnings ValidationStatus = "warnings"
	StatusErrors   ValidationStatus = "errors"
)

// RecognitionMode — способ извлечения данных из исходного файла.
type RecognitionMode string

const (
	ModeVision        RecognitionMode = "vision"
	ModePDFText       RecognitionMode = "pdf_text"
	ModePDFTextVision RecognitionMode = "pdf_text+vision"
	ModeTwoStageOCR   RecognitionMode = "ocr+json"
	ModeDocumentText  RecognitionMode = "doc_text"
	ModeAlgo          RecognitionMode = "algo"
	ModeOCRAlgo       RecognitionMode = "ocr+algo"
)

// Document — единая структурированная модель распознанного первичного документа.
type Document struct {
	Header           Header           `json:"header"`
	Items            []LineItem       `json:"items"`
	Quality          QualityMeta      `json:"quality"`
	Warnings         []Warning        `json:"warnings,omitempty"`
	ValidationStatus ValidationStatus `json:"validation_status"`
}

// Header — шапка бухгалтерского документа.
type Header struct {
	DocType        DocType      `json:"doc_type"`
	Number         string       `json:"number"`
	Date           string       `json:"date"` // YYYY-MM-DD
	Currency       string       `json:"currency"`
	Seller         Counterparty `json:"seller"`
	Buyer          Counterparty `json:"buyer"`
	Contract       string       `json:"contract,omitempty"`
	PaymentPurpose string       `json:"payment_purpose,omitempty"`
	Totals         Totals       `json:"totals"`
}

// Counterparty — реквизиты контрагента (продавца/поставщика или покупателя/заказчика).
type Counterparty struct {
	Name     string `json:"name"`
	INN      string `json:"inn,omitempty"`
	KPP      string `json:"kpp,omitempty"`
	OGRN     string `json:"ogrn,omitempty"`
	Account  string `json:"account,omitempty"`
	BIK      string `json:"bik,omitempty"`
	BankName string `json:"bank_name,omitempty"`
	Address  string `json:"address,omitempty"`
}

// Totals — итоговые суммы документа.
type Totals struct {
	AmountWithoutVAT decimal.Decimal `json:"amount_without_vat"`
	VATAmount        decimal.Decimal `json:"vat_amount"`
	TotalWithVAT     decimal.Decimal `json:"total_with_vat"`
}

// LineItem — строка табличной части документа (товар, работа, услуга).
type LineItem struct {
	LineNo           int             `json:"line_no"`
	Name             string          `json:"name"`
	Article          string          `json:"article,omitempty"`
	Unit             string          `json:"unit,omitempty"`
	Quantity         decimal.Decimal `json:"quantity"`
	Price            decimal.Decimal `json:"price"`
	VATRate          string          `json:"vat_rate,omitempty"`
	AmountWithoutVAT decimal.Decimal `json:"amount_without_vat"`
	VATAmount        decimal.Decimal `json:"vat_amount"`
	AmountWithVAT    decimal.Decimal `json:"amount_with_vat"`
	Confidence       float64         `json:"confidence,omitempty"`
	Warnings         []Warning       `json:"warnings,omitempty"`
}

// QualityMeta — метаданные качества и источника распознавания.
type QualityMeta struct {
	SourceFile      string             `json:"source_file"`
	PageCount       int                `json:"page_count"`
	Mode            RecognitionMode    `json:"mode"`
	Model           string             `json:"model,omitempty"`
	Confidence      float64            `json:"confidence,omitempty"`
	FieldConfidence map[string]float64 `json:"field_confidence,omitempty"`
	RawNotes        string             `json:"raw_notes,omitempty"`
	InputTokens     int                `json:"input_tokens,omitempty"`
	OutputTokens    int                `json:"output_tokens,omitempty"`
	Verify          *VerifyMeta        `json:"verify,omitempty"`
}

// VerifyMeta отражает результат перепроверки распознанных данных по исходному
// тексту и/или повторным OCR-вызовом.
type VerifyMeta struct {
	Checked          bool   `json:"checked"`
	Method           string `json:"method,omitempty"`
	Attempted        bool   `json:"attempted,omitempty"`
	Improved         bool   `json:"improved,omitempty"`
	UngroundedFields int    `json:"ungrounded_fields,omitempty"`
	RepairedFields   int    `json:"repaired_fields,omitempty"`
	Notes            string `json:"notes,omitempty"`
}

// Warning — предупреждение или расхождение, выявленное при распознавании/сверке.
type Warning struct {
	Severity WarningSeverity `json:"severity"`
	Code     string          `json:"code"`
	Field    string          `json:"field,omitempty"`
	Row      int             `json:"row,omitempty"` // 1-based номер строки ТЧ, 0 для шапки
	Message  string          `json:"message"`
}

// BatchResult — результат пакетного распознавания набора файлов или директории.
type BatchResult struct {
	Documents []*Document `json:"documents"`
	Errors    []FileError `json:"errors,omitempty"`
}

// FileError — ошибка обработки конкретного файла в пакете (не прерывает весь пакет).
type FileError struct {
	File  string `json:"file"`
	Error string `json:"error"`
}
