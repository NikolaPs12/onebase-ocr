package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/ivantit66/onebase/internal/odata"
	"github.com/spf13/cobra"
)

var odataCmd = &cobra.Command{
	Use:   "odata",
	Short: "Интеграция с внешней базой 1С:Предприятие 8 через стандартный интерфейс OData",
	Long: `CLI-клиент для работы с 1С:Предприятие 8 по протоколу OData (REST API, $format=json).

Параметры подключения можно передать флагами (--url, --user, --password-file)
или переменными окружения ODATA_BASE_URL, ODATA_USERNAME, ODATA_PASSWORD,
ODATA_TIMEOUT, ODATA_MAX_RETRIES, ODATA_SOFT_DELETE.`,
}

var odataListCmd = &cobra.Command{
	Use:   "list <entity>",
	Short: "Получить список объектов сущности 1С (GET с $filter/$select/$top/$skip/$orderby/$expand)",
	Args:  cobra.ExactArgs(1),
	RunE:  runODataList,
}

var odataGetCmd = &cobra.Command{
	Use:   "get <entity> <guid>",
	Short: "Получить объект сущности 1С по GUID (Ref_Key)",
	Args:  cobra.ExactArgs(2),
	RunE:  runODataGet,
}

var odataCreateCmd = &cobra.Command{
	Use:   "create <entity>",
	Short: "Создать объект в 1С (POST)",
	Args:  cobra.ExactArgs(1),
	RunE:  runODataCreate,
}

var odataUpdateCmd = &cobra.Command{
	Use:   "update <entity> <guid>",
	Short: "Частично обновить объект в 1С (PATCH)",
	Args:  cobra.ExactArgs(2),
	RunE:  runODataUpdate,
}

var odataDeleteCmd = &cobra.Command{
	Use:   "delete <entity> <guid>",
	Short: "Удалить объект или установить пометку удаления (--soft)",
	Args:  cobra.ExactArgs(2),
	RunE:  runODataDelete,
}

var odataPostCmd = &cobra.Command{
	Use:   "post <entity> <guid>",
	Short: "Провести документ 1С (POST .../Post())",
	Args:  cobra.ExactArgs(2),
	RunE:  runODataPost,
}

var odataUnpostCmd = &cobra.Command{
	Use:   "unpost <entity> <guid>",
	Short: "Отменить проведение документа 1С (POST .../Unpost())",
	Args:  cobra.ExactArgs(2),
	RunE:  runODataUnpost,
}

func init() {
	odataCmd.PersistentFlags().String("url", "", "базовый URL сервиса OData 1С (или ODATA_BASE_URL)")
	odataCmd.PersistentFlags().String("user", "", "имя пользователя 1С для Basic Auth (или ODATA_USERNAME)")
	odataCmd.PersistentFlags().String("password", "", "пароль 1С для Basic Auth (или ODATA_PASSWORD; безопаснее --password-file)")
	odataCmd.PersistentFlags().String("password-file", "", "путь к файлу с паролем 1С")
	odataCmd.PersistentFlags().Duration("timeout", 0, "таймаут HTTP-запросов (например, 30s; или ODATA_TIMEOUT)")
	odataCmd.PersistentFlags().Int("retries", -1, "число повторных попыток при 429/5xx и сетевых сбоях (или ODATA_MAX_RETRIES)")
	odataCmd.PersistentFlags().Bool("soft-delete", false, "использовать пометку удаления DeletionMark=true вместо HTTP DELETE")

	odataListCmd.Flags().String("filter", "", "выражение $filter (например, \"DeletionMark eq false\")")
	odataListCmd.Flags().StringSlice("select", nil, "список полей $select через запятую")
	odataListCmd.Flags().Int("top", 0, "ограничение числа записей $top")
	odataListCmd.Flags().Int("skip", 0, "смещение выборки $skip")
	odataListCmd.Flags().String("orderby", "", "сортировка $orderby")
	odataListCmd.Flags().StringSlice("expand", nil, "список связанных полей $expand через запятую")

	odataCreateCmd.Flags().String("data", "", "JSON-строка с данными объекта")
	odataCreateCmd.Flags().String("file", "", "путь к JSON-файлу с данными объекта")

	odataUpdateCmd.Flags().String("data", "", "JSON-строка с изменяемыми полями")
	odataUpdateCmd.Flags().String("file", "", "путь к JSON-файлу с изменяемыми полями")

	odataDeleteCmd.Flags().Bool("soft", false, "установить DeletionMark=true (PATCH) вместо физического удаления (DELETE)")

	odataCmd.AddCommand(
		odataListCmd,
		odataGetCmd,
		odataCreateCmd,
		odataUpdateCmd,
		odataDeleteCmd,
		odataPostCmd,
		odataUnpostCmd,
	)
	rootCmd.AddCommand(odataCmd)
}

func newODataClientFromCmd(cmd *cobra.Command) (*odata.ODataClient, error) {
	cfg, err := odata.LoadConfigFromEnv()
	if err != nil {
		return nil, err
	}
	cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))

	var opts []odata.Option
	if v, _ := cmd.Flags().GetString("url"); strings.TrimSpace(v) != "" {
		opts = append(opts, odata.WithBaseURL(v))
	}

	user := cfg.Username
	if v, _ := cmd.Flags().GetString("user"); cmd.Flags().Changed("user") {
		user = v
	}
	pass := cfg.Password
	if v, _ := cmd.Flags().GetString("password"); cmd.Flags().Changed("password") {
		pass = v
	}
	if pf, _ := cmd.Flags().GetString("password-file"); strings.TrimSpace(pf) != "" {
		rawPass, readErr := os.ReadFile(pf)
		if readErr != nil {
			return nil, fmt.Errorf("прочитать --password-file %q: %w", pf, readErr)
		}
		pass = strings.TrimRight(string(rawPass), "\r\n")
	}
	if user != cfg.Username || pass != cfg.Password {
		opts = append(opts, odata.WithCredentials(user, pass))
	}

	if d, _ := cmd.Flags().GetDuration("timeout"); d > 0 {
		opts = append(opts, odata.WithTimeout(d))
	}
	if r, _ := cmd.Flags().GetInt("retries"); r >= 0 {
		opts = append(opts, odata.WithRetry(r))
	}
	if cmd.Flags().Changed("soft-delete") {
		sd, _ := cmd.Flags().GetBool("soft-delete")
		opts = append(opts, odata.WithSoftDelete(sd))
	}

	return odata.NewClient(cfg, opts...)
}

func odataCommandContext(cmd *cobra.Command) (context.Context, context.CancelFunc) {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout, _ := cmd.Flags().GetDuration("timeout"); timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return context.WithTimeout(ctx, 60*time.Second)
}

func runODataList(cmd *cobra.Command, args []string) error {
	client, err := newODataClientFromCmd(cmd)
	if err != nil {
		return err
	}

	filter, _ := cmd.Flags().GetString("filter")
	selectFields, _ := cmd.Flags().GetStringSlice("select")
	top, _ := cmd.Flags().GetInt("top")
	skip, _ := cmd.Flags().GetInt("skip")
	orderBy, _ := cmd.Flags().GetString("orderby")
	expandFields, _ := cmd.Flags().GetStringSlice("expand")

	q := odata.NewQuery().
		WithFilter(filter).
		WithSelect(selectFields...).
		WithTop(top).
		WithSkip(skip).
		WithOrderBy(orderBy).
		WithExpand(expandFields...)

	ctx, cancel := odataCommandContext(cmd)
	defer cancel()

	items, err := odata.List[map[string]any](ctx, client, args[0], q)
	if err != nil {
		return err
	}
	return writeODataJSON(cmd, items)
}

func runODataGet(cmd *cobra.Command, args []string) error {
	client, err := newODataClientFromCmd(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := odataCommandContext(cmd)
	defer cancel()

	item, err := odata.Get[map[string]any](ctx, client, args[0], args[1])
	if err != nil {
		return err
	}
	return writeODataJSON(cmd, item)
}

func runODataCreate(cmd *cobra.Command, args []string) error {
	payload, err := readODataPayload(cmd)
	if err != nil {
		return err
	}
	client, err := newODataClientFromCmd(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := odataCommandContext(cmd)
	defer cancel()

	var created map[string]any
	if err := client.Create(ctx, args[0], payload, &created); err != nil {
		return err
	}
	return writeODataJSON(cmd, created)
}

func runODataUpdate(cmd *cobra.Command, args []string) error {
	payload, err := readODataPayload(cmd)
	if err != nil {
		return err
	}
	client, err := newODataClientFromCmd(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := odataCommandContext(cmd)
	defer cancel()

	var updated map[string]any
	if err := client.Update(ctx, args[0], args[1], payload, &updated); err != nil {
		return err
	}
	return writeODataJSON(cmd, updated)
}

func runODataDelete(cmd *cobra.Command, args []string) error {
	client, err := newODataClientFromCmd(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := odataCommandContext(cmd)
	defer cancel()

	soft, _ := cmd.Flags().GetBool("soft")
	if soft {
		if err := client.MarkForDeletion(ctx, args[0], args[1]); err != nil {
			return err
		}
		return writeODataJSON(cmd, map[string]any{"status": "marked_for_deletion", "entity": args[0], "guid": args[1]})
	}

	if err := client.Delete(ctx, args[0], args[1]); err != nil {
		return err
	}
	return writeODataJSON(cmd, map[string]any{"status": "deleted", "entity": args[0], "guid": args[1]})
}

func runODataPost(cmd *cobra.Command, args []string) error {
	client, err := newODataClientFromCmd(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := odataCommandContext(cmd)
	defer cancel()

	if err := client.PostDocument(ctx, args[0], args[1]); err != nil {
		return err
	}
	return writeODataJSON(cmd, map[string]any{"status": "posted", "entity": args[0], "guid": args[1]})
}

func runODataUnpost(cmd *cobra.Command, args []string) error {
	client, err := newODataClientFromCmd(cmd)
	if err != nil {
		return err
	}

	ctx, cancel := odataCommandContext(cmd)
	defer cancel()

	if err := client.UnpostDocument(ctx, args[0], args[1]); err != nil {
		return err
	}
	return writeODataJSON(cmd, map[string]any{"status": "unposted", "entity": args[0], "guid": args[1]})
}

func readODataPayload(cmd *cobra.Command) (map[string]any, error) {
	dataStr, _ := cmd.Flags().GetString("data")
	filePath, _ := cmd.Flags().GetString("file")
	if strings.TrimSpace(dataStr) != "" && strings.TrimSpace(filePath) != "" {
		return nil, fmt.Errorf("укажите либо --data, либо --file, но не оба флага одновременно")
	}

	var raw []byte
	switch {
	case strings.TrimSpace(dataStr) != "":
		raw = []byte(dataStr)
	case strings.TrimSpace(filePath) != "":
		b, err := os.ReadFile(filePath)
		if err != nil {
			return nil, fmt.Errorf("прочитать --file %q: %w", filePath, err)
		}
		raw = b
	default:
		return nil, fmt.Errorf("укажите JSON-данные через --data или --file")
	}

	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, fmt.Errorf("некорректный JSON в payload: %w", err)
	}
	return payload, nil
}

func writeODataJSON(cmd *cobra.Command, v any) error {
	enc := json.NewEncoder(cmd.OutOrStdout())
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
