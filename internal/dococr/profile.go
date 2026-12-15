package dococr

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	reIBANExtract   = regexp.MustCompile(`^[A-Z]{2}\d{2}[A-Z0-9]{11,30}$`)
	reSWIFTCode     = regexp.MustCompile(`^[A-Z]{6}[A-Z0-9]{2}(?:[A-Z0-9]{3})?$`)
	reMDIBANInline  = regexp.MustCompile(`(?i)\bMD\s*\d{2}(?:[\s\-]?[A-Z0-9]){20}\b`)
	reISO3Currency  = regexp.MustCompile(`^[A-Z]{3}$`)
	rePMRMarkers    = regexp.MustCompile(`(?i)(?:\bф\.?\s*к\.?\b|\bф/к\b|\bкуб\s+\d+|\bруб\.?\s*пмр\b|\bпмр\b|тираспол[ья]|бендер[ы]?|рыбниц[ае]|слободзе[яи]|григориопол[ья]|дубоссар[ы]?|каменк[аи]|агропромбанк|эксимбанк|приднестровск\S*\s+государственн\S*\s+университет|\bпгу\s+им\.?)`)
	reMDWordLei     = regexp.MustCompile(`(?i)(?:^|[^a-zа-яё])(?:lei|leu|лей|леев)(?:[^a-zа-яё]|$)`)
	reMDMarkerWords = regexp.MustCompile(`(?i)(?:factur[ăa]\s+fiscal[ăa]|furnizor|v[âaîi]nz[ăa]tor|cump[ăa]r[ăa]tor|cod\s*fiscal|\bidno\b|f[ăa]r[ăa]\s+tva|scutit\s+de\s+tva|cota\s+tva|total\s+spre\s+plat[ăa]|total\s+de\s+plat[ăa]|налогов\S*\s+накладн|фискальн\S*\s+код|\bmdl\b)`)
	reRUMarkerWords = regexp.MustCompile(`(?i)(?:торг-12|\bупд\b|универсальный\s+передаточный|сч[её]т-фактура|\bкпп\b|\bбик\s*[:№]?\s*04\d{7}|\bогрн\b|\bруб\.?|\brub\b|₽)`)
)

// NormalizeProfile нормализует строковое имя профиля распознавания ("ru", "md", "auto").
func NormalizeProfile(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "ru", "rus", "rf":
		return ProfileRU, nil
	case "md", "moldova", "ro":
		return ProfileMD, nil
	case "auto":
		return ProfileAuto, nil
	default:
		return "", fmt.Errorf("неизвестный профиль распознавания %q (допустимо: ru, md, auto)", raw)
	}
}

func normalizeProfileOrDefault(raw string) string {
	p, err := NormalizeProfile(raw)
	if err != nil {
		return ProfileRU
	}
	return p
}

// NormalizeIBAN удаляет пробелы/дефисы и переводит IBAN в верхний регистр.
func NormalizeIBAN(raw string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		if r == ' ' || r == '-' || r == '\t' || r == '\u00A0' || r == '\u202F' {
			continue
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			if r >= 'a' && r <= 'z' {
				r -= 'a' - 'A'
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

// IsIBANFormat проверяет базовую структуру IBAN (код страны 2 буквы + 2 контрольные цифры + BBAN).
func IsIBANFormat(s string) bool {
	norm := NormalizeIBAN(s)
	return reIBANExtract.MatchString(norm)
}

// ValidateIBANMod97 проверяет контрольную сумму IBAN по алгоритму ISO 13616 (mod-97 == 1).
func ValidateIBANMod97(iban string) error {
	norm := NormalizeIBAN(iban)
	if !reIBANExtract.MatchString(norm) {
		return fmt.Errorf("%q — некорректный формат IBAN", iban)
	}
	rearranged := norm[4:] + norm[:4]
	rem := 0
	for i := 0; i < len(rearranged); i++ {
		c := rearranged[i]
		if c >= '0' && c <= '9' {
			rem = (rem*10 + int(c-'0')) % 97
		} else if c >= 'A' && c <= 'Z' {
			v := int(c-'A') + 10
			rem = (rem*100 + v) % 97
		} else {
			return fmt.Errorf("%q — недопустимый символ в IBAN", iban)
		}
	}
	if rem != 1 {
		return fmt.Errorf("%q — неверная контрольная сумма IBAN (mod-97=%d, ожидается 1)", norm, rem)
	}
	return nil
}

// ValidateMDIBAN проверяет молдавский IBAN: MD + 22 алфавитно-цифровых символа (всего 24) и mod-97.
func ValidateMDIBAN(iban string) error {
	norm := NormalizeIBAN(iban)
	if len(norm) != 24 || !strings.HasPrefix(norm, "MD") {
		return fmt.Errorf("%q — ожидается молдавский IBAN из 24 символов (MD + 22 символа)", iban)
	}
	return ValidateIBANMod97(norm)
}

// ValidateIDNO проверяет фискальный код Молдовы (IDNO / Cod fiscal): 13 цифр, не все нули.
func ValidateIDNO(idno string) error {
	idno = strings.TrimSpace(idno)
	if len(idno) != 13 {
		return fmt.Errorf("%q — ожидается 13 цифр для IDNO/Cod fiscal, получено %d", idno, len(idno))
	}
	allZero := true
	for i := 0; i < len(idno); i++ {
		if idno[i] < '0' || idno[i] > '9' {
			return fmt.Errorf("%q — IDNO должен содержать только цифры", idno)
		}
		if idno[i] != '0' {
			allZero = false
		}
	}
	if allZero {
		return fmt.Errorf("%q — IDNO не может состоять только из нулей", idno)
	}
	return nil
}

// ValidatePMRFiscalCode проверяет фискальный код ПМР (ф.к., 8–10 цифр, не все нули).
func ValidatePMRFiscalCode(code string) error {
	code = strings.TrimSpace(code)
	if len(code) < 8 || len(code) > 10 {
		return fmt.Errorf("%q — ожидается 8–10 цифр для фискального кода", code)
	}
	allZero := true
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return fmt.Errorf("%q — фискальный код должен содержать только цифры", code)
		}
		if code[i] != '0' {
			allZero = false
		}
	}
	if allZero {
		return fmt.Errorf("%q — фискальный код не может состоять только из нулей", code)
	}
	return nil
}

func hasPMRFiscalContext(doc *Document, sourceText string) bool {
	if rePMRMarkers.MatchString(sourceText) {
		return true
	}
	if doc == nil {
		return false
	}
	for _, s := range []string{
		doc.Quality.RawNotes,
		doc.Header.Seller.Name, doc.Header.Seller.Address, doc.Header.Seller.BankName,
		doc.Header.Buyer.Name, doc.Header.Buyer.Address, doc.Header.Buyer.BankName,
		doc.Header.Department, doc.Header.BaseDocument,
	} {
		if rePMRMarkers.MatchString(s) {
			return true
		}
	}
	return false
}

func looksLikeBICSwift(raw string) bool {
	s := strings.ToUpper(strings.TrimSpace(raw))
	return reSWIFTCode.MatchString(s)
}

// ValidateBICSwift проверяет международный банковский код BIC / SWIFT (8 или 11 символов ISO 9362).
func ValidateBICSwift(bic string) error {
	s := strings.ToUpper(strings.TrimSpace(bic))
	if !reSWIFTCode.MatchString(s) {
		return fmt.Errorf("%q — некорректный формат BIC/SWIFT (ожидается 8 или 11 символов)", bic)
	}
	return nil
}

func isUnknownCurrency(cur string) bool {
	s := strings.ToUpper(strings.TrimSpace(cur))
	return s == "" || s == "UNKNOWN"
}

func normalizeCurrency(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	low := strings.ToLower(strings.Trim(s, " .,:;()[]\"'"))
	switch low {
	case "", "-", "—", "–", "null", "unknown", "не определена", "неопределена", "n/a":
		return ""
	case "rub", "rur", "руб", "руб.", "₽", "российский рубль", "рубль", "643":
		return "RUB"
	case "mdl", "lei", "leu", "лей", "леев", "mol", "moldovan leu", "молдавский лей", "498":
		return "MDL"
	case "eur", "€", "евро", "euro", "978":
		return "EUR"
	case "usd", "$", "доллар", "долл", "доллар сша", "840":
		return "USD"
	case "ron", "новый румынский лей", "946":
		return "RON"
	case "byn", "белорусский рубль", "933":
		return "BYN"
	case "kzt", "₸", "тенге", "398":
		return "KZT"
	case "uah", "грн", "грн.", "гривна", "980":
		return "UAH"
	case "cny", "¥", "юань", "156":
		return "CNY"
	}
	up := strings.ToUpper(strings.Trim(s, " .,:;()[]"))
	if reISO3Currency.MatchString(up) {
		return up
	}
	return ""
}

// detectAutoProfileFromText эвристически определяет профиль (md или ru) по тексту документа.
// Если однозначных маркеров нет, возвращает ProfileAuto.
func detectAutoProfileFromText(text string) string {
	if reMDMarkerWords.MatchString(text) || reMDIBANInline.MatchString(text) || reMDWordLei.MatchString(text) {
		return ProfileMD
	}
	if reRUMarkerWords.MatchString(text) {
		return ProfileRU
	}
	return ProfileAuto
}

// resolveEffectivePartyProfile возвращает рабочий профиль для проверки реквизитов.
func resolveEffectivePartyProfile(doc *Document, configuredProfile string) string {
	p := strings.ToLower(strings.TrimSpace(configuredProfile))
	if p == "" && doc != nil {
		p = strings.ToLower(strings.TrimSpace(doc.Quality.Profile))
	}
	if p == ProfileMD {
		return ProfileMD
	}
	if p == ProfileRU {
		return ProfileRU
	}
	if doc != nil {
		if doc.Header.DocType == DocTypeFiscalInvoice ||
			strings.EqualFold(doc.Header.Currency, "MDL") ||
			ValidateMDIBAN(doc.Header.Seller.Account) == nil ||
			ValidateMDIBAN(doc.Header.Buyer.Account) == nil ||
			ValidateIDNO(doc.Header.Seller.INN) == nil ||
			ValidateIDNO(doc.Header.Buyer.INN) == nil {
			return ProfileMD
		}
		if ValidateINN(doc.Header.Seller.INN) == nil ||
			ValidateINN(doc.Header.Buyer.INN) == nil ||
			doc.Header.Seller.KPP != "" ||
			doc.Header.Buyer.KPP != "" ||
			ValidateBIK(doc.Header.Seller.BIK) == nil ||
			ValidateBIK(doc.Header.Buyer.BIK) == nil ||
			doc.Header.DocType == DocTypeUPD ||
			doc.Header.DocType == DocTypeTORG12 ||
			doc.Header.DocType == DocTypeInvoiceVAT {
			return ProfileRU
		}
		return ProfileAuto
	}
	return ProfileRU
}
