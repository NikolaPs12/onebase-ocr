# onebase-ocr

Автономная утилита распознавания первичных бухгалтерских документов (сканы `PNG/JPEG/WEBP` и `PDF`) через Vision/Text LLM с бухгалтерской и арифметической сверкой и выгрузкой в Excel (`.xlsx`).

## Быстрая подготовка

1. Соберите `onebase-ocr.exe` (через `build.bat` в корне репозитория или `CGO_ENABLED=0 go build -ldflags="-s -w" -o onebase-ocr.exe ./cmd/onebase-ocr`).
2. Положите рядом с `onebase-ocr.exe` два файла:
   - `ocr-config.json` (на базе `ocr-config.example.json`);
   - `llm.json` (на базе `llm.example.json`) — либо встройте секцию `"llm"` прямо в `ocr-config.json`.

## Пример `ocr-config.json`

```json
{
  "paths": {
    "input_dir": "./inbox",
    "output_dir": "./out",
    "archive_dir": "./archive",
    "error_dir": "./errors"
  },
  "scan": {
    "recursive": false,
    "concurrency": 2,
    "watch": false,
    "poll_interval_sec": 10
  },
  "ocr": {
    "force_vision": false,
    "hybrid_pdf": false,
    "two_stage_ocr": false,
    "verify_ocr": false
  },
  "export": {
    "mode": "per_file",
    "write_json": false,
    "strict": false
  },
  "llm_config_file": "./llm.json"
}
```

### Примечания по конфигурации

- **Относительные пути в JSON** (`input_dir`, `output_dir`, `archive_dir`, `error_dir`, `state_file`, `llm_config_file`, а также `file:` в `api_key`) всегда резолвятся **относительно каталога самого файла конфигурации** (или каталога `.exe`), а не `CWD`. Это обеспечивает корректный запуск из ярлыка и Планировщика задач Windows.
- **Приоритет конфигурации LLM**:
  1. Флаг `--llm-config <путь>`;
  2. Встроенный объект `"llm": { ... }` в `ocr-config.json`;
  3. Файл `"llm_config_file"` в `ocr-config.json`.
- В конфигурации LLM должен быть включён `"enabled": true`, настроен профиль `"документы"` и хотя бы одна рабочая модель с `"vision": true`.
- **Защита от повторного распознавания**:
  - Если задан `archive_dir` (и он не совпадает с `input_dir`), успешно обработанные файлы переносятся в `archive_dir`.
  - Если `archive_dir` пуст или совпадает с `input_dir`, программа ведёт файл состояния `processed.json` (по умолчанию в `output_dir`, либо в `paths.state_file`) с SHA-256 хэшами и пропускает уже распознанные неизменённые файлы.
- **Коллизии имён**: при совпадении имён в `output_dir`, `archive_dir` или `error_dir` к имени добавляется суффикс `_1`, `_2` и т.д. — существующие файлы не перезаписываются.

## Пример `llm.json`

```json
{
  "enabled": true,
  "endpoints": [
    {
      "name": "openai",
      "kind": "openai",
      "api_key": "env:OPENAI_API_KEY",
      "timeout_sec": 120
    }
  ],
  "models": [
    {
      "name": "gpt-4o-mini",
      "endpoint": "openai",
      "vision": true,
      "max_tokens": 4096
    }
  ],
  "profiles": [
    {
      "task": "документы",
      "models": ["gpt-4o-mini"]
    }
  ],
  "default_profile": "документы"
}
```

Для `api_key` поддерживаются ссылки `env:VAR`, `file:./secret.key` и `enc:...` (через `internal/secrets`).

## Сценарии запуска

### 1. Двойной клик (Windows)
Поместите `ocr-config.json` (и при необходимости `llm.json`) в ту же папку, где лежит `onebase-ocr.exe`, и запустите `onebase-ocr.exe` двойным кликом:
- программа автоматически загрузит `ocr-config.json` рядом с `.exe`;
- при фатальной ошибке окно консоли не закроется мгновенно (попросит нажать `Enter`).

### 2. Планировщик задач Windows (Task Scheduler)
- Программа/сценарий: `C:\OCR\onebase-ocr.exe`
- Аргументы (опционально): `--once --no-pause` (или `--config C:\OCR\prod-ocr.json --once`)
- Рабочая папка не критична, так как относительные пути берутся относительно `ocr-config.json` / `.exe`.
- При `"export.strict": true` наличие ошибок распознавания или сверки (`StatusErrors`) вернёт код выхода `1`.

### 3. CLI и мониторинг папки (`watch`)
```powershell
# Разовый прогон с переопределением папок и сводным отчётом:
onebase-ocr.exe --in .\scans --out .\excel --archive .\done --errors .\bad --mode batch --once

# Постоянный мониторинг папки (остановка по Ctrl+C с ожиданием текущего документа):
onebase-ocr.exe --config .\ocr-config.json --watch

# Распознать один файл с сохранением JSON:
onebase-ocr.exe --in .\upd.pdf --out .\out --llm-config .\llm.json --write-json
```
