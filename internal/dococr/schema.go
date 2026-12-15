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
	DocTypeUPD             DocType = "УПД"
	DocTypeTORG12          DocType = "ТОРГ-12"
	DocTypeInvoiceVAT      DocType = "СчетФактура"
	DocTypeFiscalInvoice   DocType = "НалоговаяНакладная"
	DocTypeIncomingWaybill DocType = "ПриходнаяНакладная"
	DocTypeOutgoingWaybill DocType = "РасходнаяНакладная"
	DocTypeRequisition     DocType = "НакладнаяТребование"
	DocTypeInvoice         DocType = "СчетНаОплату"
	DocTypeAct             DocType = "Акт"
	DocTypePaymentOrder    DocType = "ПлатежноеПоручение"
	DocTypeCashReceipt     DocType = "КассовыйЧек"
	DocTypeOther           DocType = "Прочий"
)

// Региональные/учётные профили распознавания и сверки документов.
const (
	ProfileRU   = "ru"
	ProfileMD   = "md"
	ProfileAuto = "auto"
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

// ValueOrigin — происхождение числового значения в распознанном документе.
type ValueOrigin string

const (
	// OriginParsed — значение явно прочитано из оригинального документа или ответа OCR.
	OriginParsed ValueOrigin = "parsed"
	// OriginMissing — значение отсутствует, не указано (null/прочерк) или не распознано.
	OriginMissing ValueOrigin = "missing"
	// OriginComputed — значение восстановлено расчётом на основе других полей или строк.
	OriginComputed ValueOrigin = "computed"
)

// Ключи числовых полей в карте FieldOrigins для Totals и LineItem.
const (
	FieldQuantity         = "quantity"
	FieldPrice            = "price"
	FieldAmountWithoutVAT = "amount_without_vat"
	FieldVATAmount        = "vat_amount"
	FieldAmountWithVAT    = "amount_with_vat"
	FieldTotalWithVAT     = "total_with_vat"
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
	Department     string       `json:"department,omitempty"`
	MOL            string       `json:"mol,omitempty"`
	Phone          string       `json:"phone,omitempty"`
	IssuedBy       string       `json:"issued_by,omitempty"`
	BaseDocument   string       `json:"base_document,omitempty"`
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
	AmountWithoutVAT decimal.Decimal        `json:"amount_without_vat"`
	VATAmount        decimal.Decimal        `json:"vat_amount"`
	TotalWithVAT     decimal.Decimal        `json:"total_with_vat"`
	IsPageSubtotal   bool                   `json:"is_page_subtotal,omitempty"`
	FieldOrigins     map[string]ValueOrigin `json:"field_origins,omitempty"`
}

// Origin возвращает происхождение числового поля Totals ("" если метаданные не заданы).
func (t Totals) Origin(field string) ValueOrigin {
	if t.FieldOrigins == nil {
		return ""
	}
	return t.FieldOrigins[field]
}

// SetOrigin устанавливает происхождение числового поля Totals.
func (t *Totals) SetOrigin(field string, origin ValueOrigin) {
	if t == nil || origin == "" {
		return
	}
	if t.FieldOrigins == nil {
		t.FieldOrigins = make(map[string]ValueOrigin, 3)
	}
	t.FieldOrigins[field] = origin
}

// LineItem — строка табличной части документа (товар, работа, услуга).
type LineItem struct {
	LineNo           int                    `json:"line_no"`
	Name             string                 `json:"name"`
	Article          string                 `json:"article,omitempty"`
	Unit             string                 `json:"unit,omitempty"`
	Quantity         decimal.Decimal        `json:"quantity"`
	Price            decimal.Decimal        `json:"price"`
	VATRate          string                 `json:"vat_rate,omitempty"`
	AmountWithoutVAT decimal.Decimal        `json:"amount_without_vat"`
	VATAmount        decimal.Decimal        `json:"vat_amount"`
	AmountWithVAT    decimal.Decimal        `json:"amount_with_vat"`
	Confidence       float64                `json:"confidence,omitempty"`
	SourcePage       int                    `json:"source_page,omitempty"`
	PagePosition     int                    `json:"page_position,omitempty"`
	Warnings         []Warning              `json:"warnings,omitempty"`
	FieldOrigins     map[string]ValueOrigin `json:"field_origins,omitempty"`
}

// Origin возвращает происхождение числового поля LineItem ("" если метаданные не заданы).
func (it LineItem) Origin(field string) ValueOrigin {
	if it.FieldOrigins == nil {
		return ""
	}
	return it.FieldOrigins[field]
}

// SetOrigin устанавливает происхождение числового поля LineItem.
func (it *LineItem) SetOrigin(field string, origin ValueOrigin) {
	if it == nil || origin == "" {
		return
	}
	if it.FieldOrigins == nil {
		it.FieldOrigins = make(map[string]ValueOrigin, 5)
	}
	it.FieldOrigins[field] = origin
}

// QualityMeta — метаданные качества и источника распознавания.
type QualityMeta struct {
	SourceFile      string             `json:"source_file"`
	PageCount       int                `json:"page_count"`
	Profile         string             `json:"profile,omitempty"`
	Mode            RecognitionMode    `json:"mode"`
	Model           string             `json:"model,omitempty"`
	Confidence      float64            `json:"confidence,omitempty"`
	FieldConfidence map[string]float64 `json:"field_confidence,omitempty"`
	RawNotes        string             `json:"raw_notes,omitempty"`
	InputTokens     int                `json:"input_tokens,omitempty"`
	OutputTokens    int                `json:"output_tokens,omitempty"`
	FailedPages     []int              `json:"failed_pages,omitempty"`
	SkippedPages    []int              `json:"skipped_pages,omitempty"`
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

// RejectedDocument — документ, отклонённый строгой проверкой перед импортом
// (исключён из импортных листов Excel, но сохранён в диагностике).
type RejectedDocument struct {
	Document *Document `json:"document"`
	Reason   string    `json:"reason,omitempty"`
}

// BatchResult — результат пакетного распознавания набора файлов или директории.
type BatchResult struct {
	Documents []*Document        `json:"documents"`
	Errors    []FileError        `json:"errors,omitempty"`
	Rejected  []RejectedDocument `json:"rejected,omitempty"`
}

// FileError — ошибка обработки конкретного файла в пакете (не прерывает весь пакет).
type FileError struct {
	File  string `json:"file"`
	Error string `json:"error"`
}
