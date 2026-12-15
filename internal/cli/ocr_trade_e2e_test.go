package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/ivantit66/onebase/internal/dococr"
	"github.com/ivantit66/onebase/internal/excel"
	"github.com/ivantit66/onebase/internal/project"
	"github.com/ivantit66/onebase/internal/storage"
	"github.com/ivantit66/onebase/internal/ui"
	"github.com/shopspring/decimal"
	"github.com/stretchr/testify/require"
)

func TestOCR_E2E_TradeExcelImportAndPosting_Qty1000AndVATOnTop(t *testing.T) {
	ctx := context.Background()
	tradeDir := filepath.Join("..", "..", "examples", "trade")
	proj, err := project.Load(tradeDir)
	require.NoError(t, err)
	defer proj.Close()

	db, err := storage.ConnectSQLite(ctx, ":memory:")
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.Migrate(ctx, proj.Entities))
	require.NoError(t, db.MigrateRegisters(ctx, proj.Registers))
	require.NoError(t, db.MigrateInfoRegisters(ctx, proj.InfoRegisters))

	srv, reg, err := ui.NewOfflineServer(proj, db)
	require.NoError(t, err)
	defer srv.Close()

	// 1. Формируем Excel через реальный dococr.ExportExcel:
	// Количество = 1000 (без искажения в "1,000" -> 1!), НДС сверху 20%:
	// 1000 * 12.50 = 12500.00 без НДС, + 2500.00 НДС = 15000.00 с НДС.
	batch := &dococr.BatchResult{
		Documents: []*dococr.Document{{
			Header: dococr.Header{
				DocType: dococr.DocTypeUPD,
				Number:  "УПД-1000",
				Date:    "2026-06-15",
				Seller:  dococr.Counterparty{Name: `ООО "Поставщик-1000"`, INN: "7707083893"},
				Buyer:   dococr.Counterparty{Name: `ООО "Покупатель"`, INN: "500100732259"},
				Totals: dococr.Totals{
					AmountWithoutVAT: decimal.RequireFromString("12500.00"),
					VATAmount:        decimal.RequireFromString("2500.00"),
					TotalWithVAT:     decimal.RequireFromString("15000.00"),
				},
			},
			Items: []dococr.LineItem{{
				LineNo:           1,
				Name:             "Болт М10",
				Article:          "BLT-10",
				Unit:             "шт.",
				Quantity:         decimal.NewFromInt(1000),
				Price:            decimal.RequireFromString("12.50"),
				VATRate:          "20%",
				AmountWithoutVAT: decimal.RequireFromString("12500.00"),
				VATAmount:        decimal.RequireFromString("2500.00"),
				AmountWithVAT:    decimal.RequireFromString("15000.00"),
			}},
			ValidationStatus: dococr.StatusOK,
			Quality:          dococr.QualityMeta{SourceFile: "upd_1000.pdf"},
		}},
	}

	xlsxBytes, err := dococr.ExportExcel(batch)
	require.NoError(t, err)
	tmpDir := t.TempDir()
	xlsxPath := filepath.Join(tmpDir, "ocr_1000.xlsx")
	require.NoError(t, os.WriteFile(xlsxPath, xlsxBytes, 0o600))

	// Проверяем, что excel.ImportSheetRows читает количество ровно как "1000" (не "1,000" -> 1).
	itemRows, err := excel.ImportSheetRows(xlsxPath, "Позиции")
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(itemRows), 2)
	require.Equal(t, "1000", itemRows[1][10])

	// 2. Запускаем штатную обработку ЗагрузкаНакладныхИзExcel с проведением.
	msgs, runErr, callErr := srv.RunProcessor(ctx, reg, "ЗагрузкаНакладныхИзExcel",
		map[string]string{
			"ВидНакладной":              "Поступление",
			"ПроводитьДокументы":        "true",
			"ПропускатьСОшибкамиСверки": "true",
		},
		map[string]string{"ФайлExcel": xlsxPath},
		nil,
	)
	require.NoError(t, callErr)
	require.NoError(t, runErr)
	require.NotEmpty(t, msgs)

	// 3. Проверяем загруженный и проведённый документ ПоступлениеТоваров.
	docEnt := reg.GetEntity("ПоступлениеТоваров")
	require.NotNil(t, docEnt)
	docs, err := db.List(ctx, "ПоступлениеТоваров", docEnt, storage.ListParams{Limit: 10})
	require.NoError(t, err)
	require.Len(t, docs, 1)

	docRow := docs[0]
	require.Equal(t, "УПД-1000", docRow["ВходящийНомер"])
	require.Equal(t, "Сверху", docRow["СпособУчетаНДС"])
	require.Equal(t, true, docRow["posted"], "msgs: %v", msgs)
	require.InDelta(t, 12500.0, toFloat64Test(docRow["СуммаБезНДС"]), 0.01)
	require.InDelta(t, 2500.0, toFloat64Test(docRow["СуммаНДС"]), 0.01)
	require.InDelta(t, 15000.0, toFloat64Test(docRow["Сумма"]), 0.01)

	// Проверяем табличную часть: Количество == 1000 и Сумма == 15000 (проведение не затёрло на 12500!).
	tpRows, err := db.GetTablePartRows(ctx, "ПоступлениеТоваров", "Товары", mustUUIDTest(t, docRow["id"]), docEnt.TableParts[0])
	require.NoError(t, err)
	require.Len(t, tpRows, 1)
	require.InDelta(t, 1000.0, toFloat64Test(tpRows[0]["Количество"]), 0.001)
	require.InDelta(t, 12.50, toFloat64Test(tpRows[0]["Цена"]), 0.001)
	require.InDelta(t, 12500.0, toFloat64Test(tpRows[0]["СуммаБезНДС"]), 0.01)
	require.InDelta(t, 2500.0, toFloat64Test(tpRows[0]["СуммаНДС"]), 0.01)
	require.InDelta(t, 15000.0, toFloat64Test(tpRows[0]["Сумма"]), 0.01)

	// 4. Повторная загрузка того же файла НЕ должна создавать дубликат.
	msgs2, runErr2, callErr2 := srv.RunProcessor(ctx, reg, "ЗагрузкаНакладныхИзExcel",
		map[string]string{
			"ВидНакладной":              "Поступление",
			"ПроводитьДокументы":        "false",
			"ПропускатьСОшибкамиСверки": "true",
		},
		map[string]string{"ФайлExcel": xlsxPath},
		nil,
	)
	require.NoError(t, callErr2)
	require.NoError(t, runErr2)
	require.True(t, strings.Contains(strings.Join(msgs2, "\n"), "дубликат"), "msgs2=%v", msgs2)

	docsAfterDup, err := db.List(ctx, "ПоступлениеТоваров", docEnt, storage.ListParams{Limit: 10})
	require.NoError(t, err)
	require.Len(t, docsAfterDup, 1)

	// 5. Документ с 0 позициями на листе "Позиции" НЕ должен создавать фиктивную заглушку "Позиция по ...".
	emptyBatch := &dococr.BatchResult{
		Documents: []*dococr.Document{{
			Header: dococr.Header{
				DocType: dococr.DocTypeTORG12,
				Number:  "EMPTY-1",
				Date:    "2026-06-16",
				Seller:  dococr.Counterparty{Name: `ООО "Поставщик-1000"`, INN: "7707083893"},
				Totals:  dococr.Totals{TotalWithVAT: decimal.NewFromInt(500)},
			},
			ValidationStatus: dococr.StatusOK,
			Quality:          dococr.QualityMeta{SourceFile: "empty.pdf"},
		}},
	}
	emptyBytes, err := dococr.ExportExcel(emptyBatch)
	require.NoError(t, err)
	emptyXLSX := filepath.Join(tmpDir, "empty.xlsx")
	require.NoError(t, os.WriteFile(emptyXLSX, emptyBytes, 0o600))

	msgs3, runErr3, callErr3 := srv.RunProcessor(ctx, reg, "ЗагрузкаНакладныхИзExcel",
		map[string]string{
			"ВидНакладной":              "Поступление",
			"ПроводитьДокументы":        "false",
			"ПропускатьСОшибкамиСверки": "true",
		},
		map[string]string{"ФайлExcel": emptyXLSX},
		nil,
	)
	require.NoError(t, callErr3)
	require.NoError(t, runErr3)
	require.Contains(t, strings.Join(msgs3, "\n"), "отсутствуют товарные позиции")

	docsAfterEmpty, err := db.List(ctx, "ПоступлениеТоваров", docEnt, storage.ListParams{Limit: 10})
	require.NoError(t, err)
	require.Len(t, docsAfterEmpty, 1)
}

func toFloat64Test(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case uint64:
		return float64(x)
	case decimal.Decimal:
		f, _ := x.Float64()
		return f
	case *decimal.Decimal:
		if x == nil {
			return 0
		}
		f, _ := x.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f
	default:
		f, _ := strconv.ParseFloat(strings.TrimSpace(fmt.Sprint(v)), 64)
		return f
	}
}

func mustUUIDTest(t *testing.T, v any) uuid.UUID {
	t.Helper()
	switch x := v.(type) {
	case uuid.UUID:
		return x
	case [16]byte:
		return uuid.UUID(x)
	case string:
		id, err := uuid.Parse(strings.TrimSpace(x))
		require.NoError(t, err)
		return id
	default:
		id, err := uuid.Parse(strings.TrimSpace(fmt.Sprint(v)))
		require.NoError(t, err)
		return id
	}
}
