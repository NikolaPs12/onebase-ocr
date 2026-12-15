package ui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ivantit66/onebase/internal/auth"
	"github.com/ivantit66/onebase/internal/dococr"
	"github.com/ivantit66/onebase/internal/metadata"
	"github.com/ivantit66/onebase/internal/runtime"
	"github.com/ivantit66/onebase/internal/storage"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func ocrSkladTestMetadata() ([]*metadata.Entity, []*metadata.Constant) {
	entities := []*metadata.Entity{
		{
			Kind: metadata.KindCatalog,
			Name: "Контрагенты",
			Fields: []metadata.Field{
				{Name: "Наименование", Type: metadata.FieldTypeString, Required: true},
				{Name: "ФискальныйКод", Type: metadata.FieldTypeString},
			},
		},
		{
			Kind: metadata.KindCatalog,
			Name: "ЕдиницыИзмерения",
			Fields: []metadata.Field{
				{Name: "Наименование", Type: metadata.FieldTypeString, Required: true},
				{Name: "ПолноеНаименование", Type: metadata.FieldTypeString},
			},
		},
		{
			Kind: metadata.KindCatalog,
			Name: "ВидыНоменклатуры",
			Fields: []metadata.Field{
				{Name: "Наименование", Type: metadata.FieldTypeString, Required: true},
			},
		},
		{
			Kind: metadata.KindCatalog,
			Name: "Номенклатура",
			Fields: []metadata.Field{
				{Name: "Наименование", Type: metadata.FieldTypeString, Required: true},
				{Name: "ЕдиницаИзмерения", Type: "reference:ЕдиницыИзмерения", RefEntity: "ЕдиницыИзмерения"},
				{Name: "Цена", Type: metadata.FieldTypeNumber},
				{Name: "ВидНоменклатуры", Type: "reference:ВидыНоменклатуры", RefEntity: "ВидыНоменклатуры"},
			},
		},
		{
			Kind: metadata.KindCatalog,
			Name: "Склады",
			Fields: []metadata.Field{
				{Name: "Наименование", Type: metadata.FieldTypeString, Required: true},
			},
		},
		{
			Kind: metadata.KindCatalog,
			Name: "Подразделения",
			Fields: []metadata.Field{
				{Name: "Наименование", Type: metadata.FieldTypeString, Required: true},
				{Name: "СокращенноеНаименование", Type: metadata.FieldTypeString},
			},
		},
		{
			Kind: metadata.KindCatalog,
			Name: "Заявители",
			Fields: []metadata.Field{
				{Name: "Наименование", Type: metadata.FieldTypeString, Required: true},
				{Name: "КонтактныйТелефон", Type: metadata.FieldTypeString},
				{Name: "МОЛ", Type: metadata.FieldTypeBool},
				{Name: "Подразделение", Type: "reference:Подразделения", RefEntity: "Подразделения"},
			},
		},
		{
			Kind:      metadata.KindDocument,
			Name:      "Счет",
			Numerator: &metadata.Numerator{Prefix: "СЧ-", Length: 6, Period: "year"},
			Fields: []metadata.Field{
				{Name: "Номер", Type: metadata.FieldTypeString},
				{Name: "Дата", Type: metadata.FieldTypeDate, Required: true},
				{Name: "НомерСчета", Type: metadata.FieldTypeString},
				{Name: "Поставщик", Type: "reference:Контрагенты", RefEntity: "Контрагенты"},
				{Name: "Сумма", Type: metadata.FieldTypeNumber},
				{Name: "Примечание", Type: metadata.FieldTypeString},
			},
			TableParts: []metadata.TablePart{
				{
					Name: "СписокНоменклатуры",
					Fields: []metadata.Field{
						{Name: "Номенклатура", Type: "reference:Номенклатура", RefEntity: "Номенклатура"},
						{Name: "Количество", Type: metadata.FieldTypeNumber},
						{Name: "Цена", Type: metadata.FieldTypeNumber},
						{Name: "Сумма", Type: metadata.FieldTypeNumber},
					},
				},
			},
		},
		{
			Kind:      metadata.KindDocument,
			Name:      "ПриходнаяНакладная",
			Posting:   true,
			Numerator: &metadata.Numerator{Prefix: "ПН-", Length: 6, Period: "year"},
			Fields: []metadata.Field{
				{Name: "Номер", Type: metadata.FieldTypeString},
				{Name: "Дата", Type: metadata.FieldTypeDate, Required: true},
				{Name: "Склад", Type: "reference:Склады", RefEntity: "Склады"},
				{Name: "Основание", Type: metadata.FieldTypeString},
				{Name: "СчетОснование", Type: "reference:Счет", RefEntity: "Счет"},
				{Name: "НомерНакладной", Type: metadata.FieldTypeString},
				{Name: "Поставщик", Type: "reference:Контрагенты", RefEntity: "Контрагенты"},
			},
			TableParts: []metadata.TablePart{
				{
					Name: "СписокНоменклатуры",
					Fields: []metadata.Field{
						{Name: "Номенклатура", Type: "reference:Номенклатура", RefEntity: "Номенклатура"},
						{Name: "Количество", Type: metadata.FieldTypeNumber},
						{Name: "ЗакупочнаяЦенаЗаЕдиницу", Type: metadata.FieldTypeNumber},
						{Name: "ЗакупочнаяЦенаОбщая", Type: metadata.FieldTypeNumber},
					},
				},
			},
		},
		{
			Kind:      metadata.KindDocument,
			Name:      "РасходнаяНакладная",
			Posting:   true,
			Numerator: &metadata.Numerator{Prefix: "РН-", Length: 6, Period: "year"},
			Fields: []metadata.Field{
				{Name: "Номер", Type: metadata.FieldTypeString},
				{Name: "Дата", Type: metadata.FieldTypeDate, Required: true},
				{Name: "Склад", Type: "reference:Склады", RefEntity: "Склады"},
				{Name: "Подразделение", Type: "reference:Подразделения", RefEntity: "Подразделения"},
				{Name: "МОЛ", Type: "reference:Заявители", RefEntity: "Заявители"},
				{Name: "Цель", Type: metadata.FieldTypeString},
				{Name: "Основание", Type: metadata.FieldTypeString},
				{Name: "ДокументОснование", Type: "reference:ПриходнаяНакладная", RefEntity: "ПриходнаяНакладная"},
			},
			TableParts: []metadata.TablePart{
				{
					Name: "СписокНоменклатуры",
					Fields: []metadata.Field{
						{Name: "Номенклатура", Type: "reference:Номенклатура", RefEntity: "Номенклатура"},
						{Name: "Количество", Type: metadata.FieldTypeNumber},
						{Name: "ЗакупочнаяЦенаЗаЕдиницу", Type: metadata.FieldTypeNumber},
						{Name: "ЗакупочнаяЦенаОбщая", Type: metadata.FieldTypeNumber},
					},
				},
			},
		},
	}
	constants := []*metadata.Constant{
		{Name: "НазваниеОрганизации", Type: metadata.FieldTypeString},
		{Name: "ИННОрганизации", Type: metadata.FieldTypeString},
		{Name: "ОсновнойСкладУмолчание", Type: "reference:Склады"},
	}
	return entities, constants
}

func TestOCRSklad_ScenarioRoutingAndSequentialChainPosting(t *testing.T) {
	entities, constants := ocrSkladTestMetadata()
	s, ctx := newSubmitTestServer(t, entities)
	require.NoError(t, s.store.MigrateConstants(ctx, constants))
	s.reg.Load(runtime.LoadOptions{
		Entities:  entities,
		Constants: constants,
	})

	mainWhID := uuid.MustParse("aaaa1111-1111-1111-1111-111111111111")
	require.NoError(t, s.store.Upsert(ctx, "Склады", mainWhID, map[string]any{
		"Наименование": "Основной",
	}, s.reg.GetEntity("Склады")))
	unitID := uuid.MustParse("bbbb1111-1111-1111-1111-111111111111")
	require.NoError(t, s.store.Upsert(ctx, "ЕдиницыИзмерения", unitID, map[string]any{
		"Наименование":       "шт",
		"ПолноеНаименование": "Штука",
	}, s.reg.GetEntity("ЕдиницыИзмерения")))
	titanID := uuid.MustParse("cccc1111-1111-1111-1111-111111111111")
	require.NoError(t, s.store.Upsert(ctx, "Номенклатура", titanID, map[string]any{
		"Наименование":     "PR3 Титан (А3) 1,86",
		"ЕдиницаИзмерения": unitID.String(),
		"Цена":             123.0,
	}, s.reg.GetEntity("Номенклатура")))

	require.NoError(t, s.store.SetConstant(ctx, "НазваниеОрганизации", "ПГУ им. Т.Г. Шевченко"))
	require.NoError(t, s.store.SetConstant(ctx, "ИННОрганизации", "0200015584"))
	require.NoError(t, s.store.SetConstant(ctx, "ОсновнойСкладУмолчание", mainWhID.String()))

	ourOrg := s.collectOurOrgInfo(ctx)
	require.True(t, ourOrg.inns["0200015584"])
	docNames := []string{"Счет", "ПриходнаяНакладная", "РасходнаяНакладная"}

	// 1. Счёт-фактура № 700054 -> Счет
	invoiceDoc := dococr.Document{
		Header: dococr.Header{
			DocType:  dococr.DocTypeInvoice,
			Number:   "700054",
			Date:     "2026-11-24",
			Currency: "PRB",
			Seller:   dococr.Counterparty{Name: `ООО "Краски"`, INN: "0200036205"},
			Buyer:    dococr.Counterparty{Name: "ПГУ им. Т.Г. Шевченко"},
			Totals:   dococr.Totals{TotalWithVAT: decimal.RequireFromString("1107.00")},
		},
		Items: []dococr.LineItem{
			{LineNo: 1, Name: "5450 PR3 Серебро (А1) 1,86m", Unit: "шт", Quantity: decimal.RequireFromString("6"), Price: decimal.RequireFromString("123.00"), AmountWithVAT: decimal.RequireFromString("738.00")},
			{LineNo: 2, Name: "5452 PR3 Титан (А3) 1,86m", Unit: "шт", Quantity: decimal.RequireFromString("3"), Price: decimal.RequireFromString("123.00"), AmountWithVAT: decimal.RequireFromString("369.00")},
		},
	}
	entInv, _ := suggestDocumentEntityAlgoWithOrg(&invoiceDoc, docNames, ourOrg)
	require.Equal(t, "Счет", entInv)

	// 2. Расходная накладная поставщика ООО "Краски" в адрес ПГУ -> ПриходнаяНакладная
	incomingDoc := dococr.Document{
		Header: dococr.Header{
			DocType:      dococr.DocTypeOutgoingWaybill,
			Number:       "700047",
			Date:         "2026-11-24",
			BaseDocument: "700054",
			Seller:       dococr.Counterparty{Name: `ООО "Краски"`, INN: "0200036205"},
			Buyer:        dococr.Counterparty{Name: "ПГУ им. Т.Г. Шевченко"},
			Totals:       dococr.Totals{TotalWithVAT: decimal.RequireFromString("369.00")},
		},
		Items: []dococr.LineItem{
			{LineNo: 1, Name: "PR 3 Титан (А3 )1,86", Unit: "шт", Quantity: decimal.RequireFromString("3"), Price: decimal.RequireFromString("123.00"), AmountWithVAT: decimal.RequireFromString("369.00")},
		},
	}
	entIn, _ := suggestDocumentEntityAlgoWithOrg(&incomingDoc, docNames, ourOrg)
	require.Equal(t, "ПриходнаяНакладная", entIn)

	// 3. НАКЛАДНАЯ (ТРЕБОВАНИЕ) №1 255 -> РасходнаяНакладная
	reqDoc := dococr.Document{
		Header: dococr.Header{
			DocType:        dococr.DocTypeRequisition,
			Number:         "1 255",
			Date:           "2026-11-24",
			Department:     "Учебный корпус №3",
			MOL:            "Бакалина Елена Анатольевна",
			Phone:          "79612",
			BaseDocument:   "Приходная № 700047 от 24.11.26",
			PaymentPurpose: "Хознужды",
			Totals:         dococr.Totals{TotalWithVAT: decimal.RequireFromString("369.00")},
		},
		Items: []dococr.LineItem{
			{LineNo: 1, Name: "PR 3 Титан (А3 )1,86", Unit: "шт", Quantity: decimal.RequireFromString("3"), Price: decimal.RequireFromString("123.00"), AmountWithVAT: decimal.RequireFromString("369.00")},
		},
	}
	entReq, _ := suggestDocumentEntityAlgoWithOrg(&reqDoc, docNames, ourOrg)
	require.Equal(t, "РасходнаяНакладная", entReq)

	postDraft := func(entity string, doc dococr.Document) (int, map[string]any) {
		raw, err := json.Marshal(map[string]any{
			"entity":   entity,
			"document": doc,
			"post":     true,
		})
		require.NoError(t, err)
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/ui/ocr/draft", bytes.NewReader(raw))
		s.ocrCreateDraft(rr, req)
		var out map[string]any
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &out))
		return rr.Code, out
	}

	// Последовательный перенос: Счет -> ПриходнаяНакладная -> РасходнаяНакладная
	codeInv, outInv := postDraft("Счет", invoiceDoc)
	require.Equal(t, http.StatusOK, codeInv, outInv)
	invID, err := uuid.Parse(outInv["id"].(string))
	require.NoError(t, err)
	invTPRows, err := s.store.GetTablePartRows(ctx, "Счет", "СписокНоменклатуры", invID, s.reg.GetEntity("Счет").TableParts[0])
	require.NoError(t, err)
	require.Len(t, invTPRows, 2)
	require.Equal(t, titanID.String(), refString(invTPRows[1]["Номенклатура"]))

	codeIn, outIn := postDraft("ПриходнаяНакладная", incomingDoc)
	require.Equal(t, http.StatusOK, codeIn, outIn)
	require.Equal(t, true, outIn["posted"], outIn["post_error"])
	inID, err := uuid.Parse(outIn["id"].(string))
	require.NoError(t, err)

	inRow, err := s.store.GetByID(ctx, "ПриходнаяНакладная", inID, s.reg.GetEntity("ПриходнаяНакладная"))
	require.NoError(t, err)
	require.Equal(t, true, inRow["posted"])
	require.Equal(t, invID.String(), refString(inRow["СчетОснование"]))
	require.Equal(t, mainWhID.String(), refString(inRow["Склад"]))
	require.Equal(t, "700047", inRow["НомерНакладной"])

	// Проверяем, что Контрагент создался с ФискальнымКодом
	cpRows, err := s.store.List(ctx, "Контрагенты", s.reg.GetEntity("Контрагенты"), storage.ListParams{Limit: 10, RowFilterEvaluated: true})
	require.NoError(t, err)
	require.Len(t, cpRows, 1)
	require.Equal(t, "0200036205", cpRows[0]["ФискальныйКод"])
	require.Equal(t, cpRows[0]["id"], refString(inRow["Поставщик"]))

	// Проверяем нечёткое сопоставление номенклатуры ("PR 3 Титан (А3 )1,86" -> pre-seeded titanID)
	inTPRows, err := s.store.GetTablePartRows(ctx, "ПриходнаяНакладная", "СписокНоменклатуры", inID, s.reg.GetEntity("ПриходнаяНакладная").TableParts[0])
	require.NoError(t, err)
	require.Len(t, inTPRows, 1)
	require.Equal(t, titanID.String(), refString(inTPRows[0]["Номенклатура"]))

	// Проводим РасходнуюНакладную и проверяем Подразделение + МОЛ + Телефон + ДокументОснование
	codeReq, outReq := postDraft("РасходнаяНакладная", reqDoc)
	require.Equal(t, http.StatusOK, codeReq, outReq)
	require.Equal(t, true, outReq["posted"], outReq["post_error"])
	reqID, err := uuid.Parse(outReq["id"].(string))
	require.NoError(t, err)

	reqRow, err := s.store.GetByID(ctx, "РасходнаяНакладная", reqID, s.reg.GetEntity("РасходнаяНакладная"))
	require.NoError(t, err)
	require.Equal(t, true, reqRow["posted"])
	require.Equal(t, inID.String(), refString(reqRow["ДокументОснование"]))

	deptRows, err := s.store.List(ctx, "Подразделения", s.reg.GetEntity("Подразделения"), storage.ListParams{Limit: 10, RowFilterEvaluated: true})
	require.NoError(t, err)
	require.Len(t, deptRows, 1)
	require.Equal(t, "Учебный корпус №3", deptRows[0]["Наименование"])

	molRows, err := s.store.List(ctx, "Заявители", s.reg.GetEntity("Заявители"), storage.ListParams{Limit: 10, RowFilterEvaluated: true})
	require.NoError(t, err)
	require.Len(t, molRows, 1)
	require.Equal(t, "Бакалина Елена Анатольевна", molRows[0]["Наименование"])
	require.Equal(t, "79612", molRows[0]["КонтактныйТелефон"])
	require.Contains(t, []any{true, int64(1), float64(1)}, molRows[0]["МОЛ"])

	// Ошибка сверки OCR -> при post:true сохраняется черновик (не проводится)
	badDoc := incomingDoc
	badDoc.Header.Number = "700099"
	badDoc.ValidationStatus = dococr.StatusErrors
	codeBad, outBad := postDraft("ПриходнаяНакладная", badDoc)
	require.Equal(t, http.StatusOK, codeBad, outBad)
	require.Equal(t, false, outBad["posted"])
	require.Contains(t, outBad["post_error"], "черновик")

	// 1-буквенное кириллическое расхождение серии ("ЦЕТ00028378" vs "ЦБТ00028378") связывается,
	// а разные номера ("ЦБТ00028378" vs "ЦБТ00010301") не смешиваются.
	require.True(t, docNumberMatchesRef("ЦЕТ00028378", "ЦБТ00028378"))
	require.False(t, docNumberMatchesRef("ЦЕТ00028378", "ЦБТ00010301"))
}

func TestOCRLocalModelsControl_RBACAndValidation(t *testing.T) {
	// Не-админ (с активной authRepo) не может запускать/останавливать локальные модели.
	sAuth, baseReq := flaggedUserAndServer(t)
	reqForbidden := httptest.NewRequest(http.MethodPost, "/ui/ocr/local-models/control", strings.NewReader(`{"action":"stop_all"}`))
	reqForbidden = reqForbidden.WithContext(baseReq.Context())
	rrForbidden := httptest.NewRecorder()
	sAuth.ocrLocalModelsControl(rrForbidden, reqForbidden)
	require.Equal(t, http.StatusForbidden, rrForbidden.Code)

	entities, _ := ocrSkladTestMetadata()
	s, _ := newSubmitTestServer(t, entities)

	// Админ: некорректное действие → 400.
	admin := &auth.User{ID: "u-admin", Login: "admin", IsAdmin: true}
	reqBad := httptest.NewRequest(http.MethodPost, "/ui/ocr/local-models/control", strings.NewReader(`{"action":"invalid"}`))
	reqBad = reqBad.WithContext(auth.ContextWithUser(reqBad.Context(), admin))
	rrBad := httptest.NewRecorder()
	s.ocrLocalModelsControl(rrBad, reqBad)
	require.Equal(t, http.StatusBadRequest, rrBad.Code)

	// Админ: stop_all → 200 OK.
	reqStop := httptest.NewRequest(http.MethodPost, "/ui/ocr/local-models/control", strings.NewReader(`{"action":"stop_all"}`))
	reqStop = reqStop.WithContext(auth.ContextWithUser(reqStop.Context(), admin))
	rrStop := httptest.NewRecorder()
	s.ocrLocalModelsControl(rrStop, reqStop)
	require.Equal(t, http.StatusOK, rrStop.Code)
}
