// Package ocrqueue реализует файловую очередь обработки Excel-отчётов OCR:
//   - транзакционное хранение операционного состояния очереди в SQLite и экспорт-витрину в главный Excel-файл
//     (со статусами «Загружено», «В обработке», «Обработано», «Ошибка»);
//   - мониторинг каталога новых .xlsx (fsnotify + проверка завершённости записи + дедупликация);
//   - фоновый обработчик и cron-планировщик с атомарной межпроцессной OS-блокировкой и восстановлением зависших записей.
package ocrqueue

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/xuri/excelize/v2"
	_ "modernc.org/sqlite"
)

// Допустимые значения колонки «Состояние» в очереди и главной Excel-таблице.
const (
	StatusLoaded     = "Загружено"
	StatusProcessing = "В обработке"
	StatusProcessed  = "Обработано"
	StatusError      = "Ошибка"
)

const (
	registrySheetName    = "Реестр файлов"
	defaultLockTimeout   = 15 * time.Second
	defaultLockStale     = 2 * time.Minute
	defaultStaleJobLease = 30 * time.Minute
	defaultMaxAttempts   = 5
	timeLayout           = "2006-01-02 15:04:05"
)

var (
	// ErrLockTimeout возвращается, если не удалось получить блокировку реестра за отведённое время.
	ErrLockTimeout = errors.New("ocrqueue: таймаут ожидания блокировки реестра очереди")

	inProcLocksMu sync.Mutex
	inProcLocks   = make(map[string]chan struct{})
)

// Entry — одна строка реестра файлов очереди OCR.
type Entry struct {
	ID        string `json:"id"`
	FileName  string `json:"file_name"`
	FilePath  string `json:"file_path"`
	FileSize  int64  `json:"file_size"`
	SHA256    string `json:"sha256"`
	AddedAt   string `json:"added_at"`
	Status    string `json:"status"`
	UpdatedAt string `json:"updated_at"`
	Attempts  int    `json:"attempts"`
	Note      string `json:"note"`
}

// Registry управляет очередью OCR-файлов в транзакционной SQLite БД (<Path>.db)
// и поддерживает синхронизацию витринного Excel-файла (<Path>) в режиме best-effort.
type Registry struct {
	Path        string
	LockTimeout time.Duration
	LockStale   time.Duration
	Logf        func(format string, args ...any)
	nowFn       func() time.Time
}

// NewRegistry создаёт менеджер очереди по указанному пути главной Excel-таблицы.
func NewRegistry(path string) *Registry {
	abs, err := filepath.Abs(path)
	if err == nil {
		path = abs
	}
	return &Registry{
		Path:        path,
		LockTimeout: defaultLockTimeout,
		LockStale:   defaultLockStale,
		nowFn:       time.Now,
	}
}

func (r *Registry) now() time.Time {
	if r.nowFn != nil {
		return r.nowFn()
	}
	return time.Now()
}

func (r *Registry) dbPath() string {
	return r.Path + ".db"
}

func (r *Registry) logf(format string, args ...any) {
	if r.Logf != nil {
		r.Logf(format, args...)
	}
}

// Ensure инициализирует БД очереди, мигрирует существующий Excel-реестр при первом запуске
// и формирует витринный Excel-файл с заголовками.
func (r *Registry) Ensure() error {
	var snapshot []Entry
	err := r.withLock(func() error {
		db, err := r.openDBLocked()
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()

		entries, err := loadEntriesFromDB(db)
		if err != nil {
			return err
		}
		snapshot = entries
		return nil
	})
	if err != nil {
		return err
	}
	r.saveShowcaseBestEffort(snapshot)
	return nil
}

// List возвращает текущие строки реестра из транзакционного хранилища.
func (r *Registry) List() ([]Entry, error) {
	var out []Entry
	err := r.withLock(func() error {
		db, err := r.openDBLocked()
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()

		entries, err := loadEntriesFromDB(db)
		if err != nil {
			return err
		}
		out = entries
		return nil
	})
	return out, err
}

// Enqueue добавляет новый Excel-файл в очередь со статусом «Загружено».
// Возвращает added=false, если файл с тем же путём или SHA-256 уже есть в реестре.
func (r *Registry) Enqueue(filePath string) (entry Entry, added bool, err error) {
	abs, err := filepath.Abs(filePath)
	if err != nil {
		return Entry{}, false, fmt.Errorf("ocrqueue: путь %q: %w", filePath, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return Entry{}, false, fmt.Errorf("ocrqueue: stat %q: %w", abs, err)
	}
	if info.IsDir() {
		return Entry{}, false, fmt.Errorf("ocrqueue: %q является каталогом", abs)
	}
	hash, err := fileSHA256(abs)
	if err != nil {
		return Entry{}, false, fmt.Errorf("ocrqueue: хеш %q: %w", abs, err)
	}

	normNew := normalizePathKey(abs)
	var snapshot []Entry

	err = r.withLock(func() error {
		db, err := r.openDBLocked()
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()

		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("ocrqueue: начать транзакцию Enqueue: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		existing, found, err := findDuplicateTx(tx, normNew, hash)
		if err != nil {
			return err
		}
		if found {
			entry = existing
			added = false
			return nil
		}

		var nextSeq int64
		if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), 0) + 1 FROM ocr_queue_entries`).Scan(&nextSeq); err != nil {
			return fmt.Errorf("ocrqueue: вычислить ID записи: %w", err)
		}

		nowStr := r.now().Format(timeLayout)
		entry = Entry{
			ID:        strconv.FormatInt(nextSeq, 10),
			FileName:  filepath.Base(abs),
			FilePath:  abs,
			FileSize:  info.Size(),
			SHA256:    hash,
			AddedAt:   nowStr,
			Status:    StatusLoaded,
			UpdatedAt: nowStr,
			Attempts:  0,
			Note:      "",
		}
		if _, err := tx.Exec(`
			INSERT INTO ocr_queue_entries
				(id, file_name, file_path, norm_path, file_size, sha256, added_at, status, updated_at, attempts, max_attempts, note)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			entry.ID, entry.FileName, entry.FilePath, normNew, entry.FileSize, entry.SHA256,
			entry.AddedAt, entry.Status, entry.UpdatedAt, entry.Attempts, defaultMaxAttempts, entry.Note,
		); err != nil {
			return fmt.Errorf("ocrqueue: добавить запись в очередь: %w", err)
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("ocrqueue: зафиксировать Enqueue: %w", err)
		}
		added = true
		snapshot, _ = loadEntriesFromDB(db)
		return nil
	})
	if err == nil && added && snapshot != nil {
		r.saveShowcaseBestEffort(snapshot)
	}
	return entry, added, err
}

// RecoverStale возвращает в статус «Загружено» записи, зависшие в статусе
// «В обработке» дольше staleAfter, либо переводит их в терминальный статус «Ошибка»,
// если лимит попыток уже исчерпан.
func (r *Registry) RecoverStale(staleAfter time.Duration) (int, error) {
	if staleAfter <= 0 {
		staleAfter = defaultStaleJobLease
	}
	recovered := 0
	var snapshot []Entry

	err := r.withLock(func() error {
		db, err := r.openDBLocked()
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()

		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("ocrqueue: начать транзакцию RecoverStale: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		rows, err := tx.Query(`
			SELECT seq, updated_at, attempts, max_attempts, note
			FROM ocr_queue_entries
			WHERE status = ?
			ORDER BY seq ASC`, StatusProcessing)
		if err != nil {
			return fmt.Errorf("ocrqueue: выбрать зависшие записи: %w", err)
		}
		type staleRow struct {
			seq         int64
			updatedAt   string
			attempts    int
			maxAttempts int
			note        string
		}
		var staleRows []staleRow
		for rows.Next() {
			var sr staleRow
			if err := rows.Scan(&sr.seq, &sr.updatedAt, &sr.attempts, &sr.maxAttempts, &sr.note); err != nil {
				_ = rows.Close()
				return fmt.Errorf("ocrqueue: сканировать зависшую запись: %w", err)
			}
			staleRows = append(staleRows, sr)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("ocrqueue: чтение зависших записей: %w", err)
		}
		_ = rows.Close()

		cutoff := r.now().Add(-staleAfter)
		nowStr := r.now().Format(timeLayout)
		for _, sr := range staleRows {
			upd, parseErr := time.ParseInLocation(timeLayout, sr.updatedAt, r.now().Location())
			if parseErr != nil || upd.Before(cutoff) {
				maxAtt := sr.maxAttempts
				if maxAtt <= 0 {
					maxAtt = defaultMaxAttempts
				}
				nextStatus := StatusLoaded
				noteExtra := "возвращено из зависшего состояния «В обработке»"
				if sr.attempts >= maxAtt {
					nextStatus = StatusError
					noteExtra = fmt.Sprintf("превышен лимит попыток (%d) после зависания в обработке", maxAtt)
				}
				newNote := appendNote(sr.note, noteExtra)
				if _, err := tx.Exec(`
					UPDATE ocr_queue_entries
					SET status = ?, updated_at = ?, note = ?
					WHERE seq = ?`,
					nextStatus, nowStr, newNote, sr.seq,
				); err != nil {
					return fmt.Errorf("ocrqueue: обновить зависшую запись: %w", err)
				}
				recovered++
			}
		}
		if recovered == 0 {
			return nil
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("ocrqueue: зафиксировать RecoverStale: %w", err)
		}
		snapshot, _ = loadEntriesFromDB(db)
		return nil
	})
	if err == nil && recovered > 0 && snapshot != nil {
		r.saveShowcaseBestEffort(snapshot)
	}
	return recovered, err
}

// ClaimNext находит первую запись со статусом «Загружено» (и числом попыток < maxAttempts),
// переводит её в статус «В обработке», увеличивает счётчик попыток и атомарно сохраняет состояние.
// Если подходящих записей нет — возвращает (Entry{}, false, nil).
func (r *Registry) ClaimNext(maxAttempts int) (claimed Entry, ok bool, err error) {
	return r.ClaimNextExcluding(maxAttempts, nil)
}

// ClaimNextExcluding работает аналогично ClaimNext, но пропускает пути из exclude
// (ключи — normalizePathKey), чтобы файл, упавший в текущем тике, не повторялся
// мгновенно в цикле, а ждал следующего запуска по расписанию.
func (r *Registry) ClaimNextExcluding(maxAttempts int, exclude map[string]bool) (claimed Entry, ok bool, err error) {
	if maxAttempts <= 0 {
		maxAttempts = defaultMaxAttempts
	}
	var snapshot []Entry

	err = r.withLock(func() error {
		db, err := r.openDBLocked()
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()

		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("ocrqueue: начать транзакцию ClaimNext: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		rows, err := tx.Query(`
			SELECT seq, id, file_name, file_path, norm_path, file_size, sha256, added_at, status, updated_at, attempts, note
			FROM ocr_queue_entries
			WHERE status = ? AND attempts < ?
			ORDER BY seq ASC`, StatusLoaded, maxAttempts)
		if err != nil {
			return fmt.Errorf("ocrqueue: выбрать следующую запись: %w", err)
		}
		var cand Entry
		var candSeq int64
		var found bool
		for rows.Next() {
			var seq int64
			var normPath string
			var e Entry
			if err := rows.Scan(&seq, &e.ID, &e.FileName, &e.FilePath, &normPath, &e.FileSize, &e.SHA256, &e.AddedAt, &e.Status, &e.UpdatedAt, &e.Attempts, &e.Note); err != nil {
				_ = rows.Close()
				return fmt.Errorf("ocrqueue: сканировать кандидата ClaimNext: %w", err)
			}
			if len(exclude) > 0 && exclude[normPath] {
				continue
			}
			candSeq = seq
			cand = e
			found = true
			break
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("ocrqueue: чтение кандидатов ClaimNext: %w", err)
		}
		_ = rows.Close()

		if !found {
			return nil
		}

		cand.Status = StatusProcessing
		cand.Attempts++
		cand.UpdatedAt = r.now().Format(timeLayout)
		if _, err := tx.Exec(`
			UPDATE ocr_queue_entries
			SET status = ?, attempts = ?, max_attempts = ?, updated_at = ?
			WHERE seq = ?`,
			cand.Status, cand.Attempts, maxAttempts, cand.UpdatedAt, candSeq,
		); err != nil {
			return fmt.Errorf("ocrqueue: захватить запись в обработку: %w", err)
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("ocrqueue: зафиксировать ClaimNext: %w", err)
		}
		claimed = cand
		ok = true
		snapshot, _ = loadEntriesFromDB(db)
		return nil
	})
	if err == nil && ok && snapshot != nil {
		r.saveShowcaseBestEffort(snapshot)
	}
	return claimed, ok, err
}

// MarkProcessed переводит запись в статус «Обработано» и сохраняет состояние.
func (r *Registry) MarkProcessed(filePath, note string) error {
	return r.updateStatus(filePath, StatusProcessed, note, false)
}

// ReleaseOnError возвращает запись в статус «Загружено» с текстом ошибки при наличии
// оставшихся попыток, или переводит в терминальный статус «Ошибка» при достижении maxAttempts.
func (r *Registry) ReleaseOnError(filePath, errMsg string) error {
	cleanErr := strings.TrimSpace(errMsg)
	note := "Ошибка: " + cleanErr
	return r.updateStatus(filePath, StatusLoaded, note, true)
}

func (r *Registry) updateStatus(filePath, status, note string, checkExhausted bool) error {
	if !isValidStatus(status) {
		return fmt.Errorf("ocrqueue: недопустимый статус %q", status)
	}
	abs, err := filepath.Abs(filePath)
	if err != nil {
		abs = filePath
	}
	targetKey := normalizePathKey(abs)
	var snapshot []Entry

	err = r.withLock(func() error {
		db, err := r.openDBLocked()
		if err != nil {
			return err
		}
		defer func() { _ = db.Close() }()

		tx, err := db.Begin()
		if err != nil {
			return fmt.Errorf("ocrqueue: начать транзакцию updateStatus: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		var seq int64
		var attempts, maxAttempts int
		var existingNote string
		if err := tx.QueryRow(`
			SELECT seq, attempts, max_attempts, note
			FROM ocr_queue_entries
			WHERE norm_path = ?`, targetKey).Scan(&seq, &attempts, &maxAttempts, &existingNote); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("ocrqueue: файл %q не найден в реестре", abs)
			}
			return fmt.Errorf("ocrqueue: найти файл %q в реестре: %w", abs, err)
		}

		finalStatus := status
		finalNote := existingNote
		trimmedNote := strings.TrimSpace(note)
		if trimmedNote != "" {
			finalNote = trimmedNote
		}
		if checkExhausted {
			maxAtt := maxAttempts
			if maxAtt <= 0 {
				maxAtt = defaultMaxAttempts
			}
			if attempts >= maxAtt {
				finalStatus = StatusError
				errBody := strings.TrimSpace(strings.TrimPrefix(trimmedNote, "Ошибка:"))
				if errBody != "" {
					finalNote = fmt.Sprintf("Ошибка (попытки %d/%d исчерпаны): %s", attempts, maxAtt, errBody)
				} else {
					finalNote = fmt.Sprintf("Ошибка: исчерпан лимит попыток (%d)", maxAtt)
				}
			}
		}

		nowStr := r.now().Format(timeLayout)
		if _, err := tx.Exec(`
			UPDATE ocr_queue_entries
			SET status = ?, updated_at = ?, note = ?
			WHERE seq = ?`,
			finalStatus, nowStr, finalNote, seq,
		); err != nil {
			return fmt.Errorf("ocrqueue: обновить статус %q: %w", abs, err)
		}

		if err := tx.Commit(); err != nil {
			return fmt.Errorf("ocrqueue: зафиксировать updateStatus: %w", err)
		}
		snapshot, _ = loadEntriesFromDB(db)
		return nil
	})
	if err == nil && snapshot != nil {
		r.saveShowcaseBestEffort(snapshot)
	}
	return err
}

func (r *Registry) openDBLocked() (*sql.DB, error) {
	dir := filepath.Dir(r.Path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("ocrqueue: создать каталог %q: %w", dir, err)
	}

	db, err := sql.Open("sqlite", r.dbPath())
	if err != nil {
		return nil, fmt.Errorf("ocrqueue: открыть БД очереди %q: %w", r.dbPath(), err)
	}
	db.SetMaxOpenConns(1)

	closeWithErr := func(wrapErr error) (*sql.DB, error) {
		_ = db.Close()
		return nil, wrapErr
	}

	for _, pragma := range []string{
		"PRAGMA busy_timeout = 15000;",
		"PRAGMA journal_mode = WAL;",
		"PRAGMA synchronous = NORMAL;",
	} {
		if _, pErr := db.Exec(pragma); pErr != nil {
			return closeWithErr(fmt.Errorf("ocrqueue: применить %s: %w", pragma, pErr))
		}
	}

	if err := ensureQueueSchema(db); err != nil {
		return closeWithErr(err)
	}
	if err := r.migrateLegacyShowcaseOnce(db); err != nil {
		return closeWithErr(err)
	}
	return db, nil
}

func ensureQueueSchema(db *sql.DB) error {
	const ddl = `
CREATE TABLE IF NOT EXISTS ocr_queue_meta (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS ocr_queue_entries (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL,
	file_name TEXT NOT NULL,
	file_path TEXT NOT NULL,
	norm_path TEXT NOT NULL UNIQUE,
	file_size INTEGER NOT NULL DEFAULT 0,
	sha256 TEXT NOT NULL DEFAULT '',
	added_at TEXT NOT NULL,
	status TEXT NOT NULL,
	updated_at TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	max_attempts INTEGER NOT NULL DEFAULT 5,
	note TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_ocr_queue_sha256 ON ocr_queue_entries(sha256);
CREATE INDEX IF NOT EXISTS idx_ocr_queue_status_seq ON ocr_queue_entries(status, seq);`
	if _, err := db.Exec(ddl); err != nil {
		return fmt.Errorf("ocrqueue: создать схему БД очереди: %w", err)
	}
	return nil
}

func (r *Registry) migrateLegacyShowcaseOnce(db *sql.DB) error {
	var migrated string
	err := db.QueryRow(`SELECT value FROM ocr_queue_meta WHERE key = 'xlsx_migrated'`).Scan(&migrated)
	if err == nil && migrated == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("ocrqueue: проверить статус миграции: %w", err)
	}

	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("ocrqueue: начать транзакцию миграции: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var count int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM ocr_queue_entries`).Scan(&count); err != nil {
		return fmt.Errorf("ocrqueue: посчитать записи при миграции: %w", err)
	}
	if count == 0 {
		if _, statErr := os.Stat(r.Path); statErr == nil {
			legacyEntries, loadErr := r.loadShowcaseXLSX()
			if loadErr == nil {
				for idx, e := range legacyEntries {
					id := strings.TrimSpace(e.ID)
					if id == "" {
						id = strconv.Itoa(idx + 1)
					}
					fp := e.FilePath
					if abs, aErr := filepath.Abs(fp); aErr == nil {
						fp = abs
					}
					norm := normalizePathKey(fp)
					if norm == "" {
						continue
					}
					st := e.Status
					if !isValidStatus(st) {
						st = StatusLoaded
					}
					if _, insErr := tx.Exec(`
						INSERT OR IGNORE INTO ocr_queue_entries
							(id, file_name, file_path, norm_path, file_size, sha256, added_at, status, updated_at, attempts, max_attempts, note)
						VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
						id, e.FileName, fp, norm, e.FileSize, e.SHA256,
						e.AddedAt, st, e.UpdatedAt, e.Attempts, defaultMaxAttempts, e.Note,
					); insErr != nil {
						return fmt.Errorf("ocrqueue: перенести строку %q: %w", fp, insErr)
					}
				}
			} else {
				r.logf("ocrqueue: пропуск миграции старого Excel %q: %v", r.Path, loadErr)
			}
		}
	}

	if _, err := tx.Exec(`INSERT OR REPLACE INTO ocr_queue_meta (key, value) VALUES ('xlsx_migrated', '1')`); err != nil {
		return fmt.Errorf("ocrqueue: сохранить флаг миграции: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("ocrqueue: зафиксировать миграцию: %w", err)
	}
	return nil
}

func loadEntriesFromDB(db *sql.DB) ([]Entry, error) {
	rows, err := db.Query(`
		SELECT id, file_name, file_path, file_size, sha256, added_at, status, updated_at, attempts, note
		FROM ocr_queue_entries
		ORDER BY seq ASC`)
	if err != nil {
		return nil, fmt.Errorf("ocrqueue: прочитать записи очереди: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []Entry
	for rows.Next() {
		var e Entry
		if err := rows.Scan(&e.ID, &e.FileName, &e.FilePath, &e.FileSize, &e.SHA256, &e.AddedAt, &e.Status, &e.UpdatedAt, &e.Attempts, &e.Note); err != nil {
			return nil, fmt.Errorf("ocrqueue: сканировать запись очереди: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("ocrqueue: ошибка обхода записей очереди: %w", err)
	}
	return out, nil
}

func findDuplicateTx(tx *sql.Tx, normPath, sha256Hash string) (Entry, bool, error) {
	var e Entry
	var err error
	if sha256Hash != "" {
		err = tx.QueryRow(`
			SELECT id, file_name, file_path, file_size, sha256, added_at, status, updated_at, attempts, note
			FROM ocr_queue_entries
			WHERE norm_path = ? OR sha256 = ?
			ORDER BY seq ASC
			LIMIT 1`, normPath, sha256Hash).
			Scan(&e.ID, &e.FileName, &e.FilePath, &e.FileSize, &e.SHA256, &e.AddedAt, &e.Status, &e.UpdatedAt, &e.Attempts, &e.Note)
	} else {
		err = tx.QueryRow(`
			SELECT id, file_name, file_path, file_size, sha256, added_at, status, updated_at, attempts, note
			FROM ocr_queue_entries
			WHERE norm_path = ?
			LIMIT 1`, normPath).
			Scan(&e.ID, &e.FileName, &e.FilePath, &e.FileSize, &e.SHA256, &e.AddedAt, &e.Status, &e.UpdatedAt, &e.Attempts, &e.Note)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, fmt.Errorf("ocrqueue: проверить дубликат в очереди: %w", err)
	}
	return e, true, nil
}

func (r *Registry) loadShowcaseXLSX() ([]Entry, error) {
	f, err := excelize.OpenFile(r.Path)
	if err != nil {
		return nil, fmt.Errorf("ocrqueue: открыть реестр %q: %w", r.Path, err)
	}
	defer func() { _ = f.Close() }()

	sheet := registrySheetName
	if idx, _ := f.GetSheetIndex(sheet); idx < 0 {
		sheets := f.GetSheetList()
		if len(sheets) == 0 {
			return nil, nil
		}
		sheet = sheets[0]
	}

	rows, err := f.GetRows(sheet)
	if err != nil {
		return nil, fmt.Errorf("ocrqueue: прочитать строки реестра: %w", err)
	}
	if len(rows) <= 1 {
		return nil, nil
	}

	entries := make([]Entry, 0, len(rows)-1)
	for _, row := range rows[1:] {
		get := func(i int) string {
			if i < len(row) {
				return strings.TrimSpace(row[i])
			}
			return ""
		}
		fp := get(2)
		if fp == "" {
			continue
		}
		size, _ := strconv.ParseInt(get(3), 10, 64)
		attempts, _ := strconv.Atoi(get(8))
		status := get(6)
		if !isValidStatus(status) {
			status = StatusLoaded
		}
		entries = append(entries, Entry{
			ID:        get(0),
			FileName:  get(1),
			FilePath:  fp,
			FileSize:  size,
			SHA256:    get(4),
			AddedAt:   get(5),
			Status:    status,
			UpdatedAt: get(7),
			Attempts:  attempts,
			Note:      get(9),
		})
	}
	return entries, nil
}

func (r *Registry) saveShowcaseBestEffort(entries []Entry) {
	if err := r.withLock(func() error {
		return r.saveShowcaseLocked(entries)
	}); err != nil {
		r.logf("ocrqueue: не удалось обновить витринный Excel %q (состояние сохранено в БД): %v", r.Path, err)
	}
}

func (r *Registry) saveShowcaseLocked(entries []Entry) error {
	dir := filepath.Dir(r.Path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("ocrqueue: создать каталог %q: %w", dir, err)
	}

	f := excelize.NewFile()
	defer func() { _ = f.Close() }()

	if err := f.SetSheetName("Sheet1", registrySheetName); err != nil {
		return err
	}

	headers := []string{
		"ID", "Имя файла", "Путь к файлу", "Размер (байт)", "SHA-256",
		"Дата добавления", "Состояние", "Дата изменения", "Попыток", "Последняя ошибка / Комментарий",
	}

	borders := []excelize.Border{
		{Type: "left", Color: "CBD5E1", Style: 1},
		{Type: "right", Color: "CBD5E1", Style: 1},
		{Type: "top", Color: "CBD5E1", Style: 1},
		{Type: "bottom", Color: "CBD5E1", Style: 1},
	}
	headerStyle, _ := f.NewStyle(&excelize.Style{
		Fill:      excelize.Fill{Type: "pattern", Color: []string{"E2E8F0"}, Pattern: 1},
		Font:      &excelize.Font{Bold: true, Color: "0F172A"},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "center", WrapText: true},
		Border:    borders,
	})
	cellStyle, _ := f.NewStyle(&excelize.Style{
		Alignment: &excelize.Alignment{Vertical: "top"},
		Border:    borders,
	})
	loadedStyle, _ := f.NewStyle(&excelize.Style{
		Fill:      excelize.Fill{Type: "pattern", Color: []string{"DBEAFE"}, Pattern: 1},
		Font:      &excelize.Font{Bold: true, Color: "1E40AF"},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "top"},
		Border:    borders,
	})
	procStyle, _ := f.NewStyle(&excelize.Style{
		Fill:      excelize.Fill{Type: "pattern", Color: []string{"FEF3C7"}, Pattern: 1},
		Font:      &excelize.Font{Bold: true, Color: "92400E"},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "top"},
		Border:    borders,
	})
	doneStyle, _ := f.NewStyle(&excelize.Style{
		Fill:      excelize.Fill{Type: "pattern", Color: []string{"DCFCE7"}, Pattern: 1},
		Font:      &excelize.Font{Bold: true, Color: "166534"},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "top"},
		Border:    borders,
	})
	errStyle, _ := f.NewStyle(&excelize.Style{
		Fill:      excelize.Fill{Type: "pattern", Color: []string{"FEE2E2"}, Pattern: 1},
		Font:      &excelize.Font{Bold: true, Color: "991B1B"},
		Alignment: &excelize.Alignment{Horizontal: "center", Vertical: "top"},
		Border:    borders,
	})

	for ci, h := range headers {
		cell, _ := excelize.CoordinatesToCellName(ci+1, 1)
		if err := f.SetCellValue(registrySheetName, cell, h); err != nil {
			return err
		}
		_ = f.SetCellStyle(registrySheetName, cell, cell, headerStyle)
	}
	_ = f.SetRowHeight(registrySheetName, 1, 24)
	_ = f.SetPanes(registrySheetName, &excelize.Panes{
		Freeze:      true,
		YSplit:      1,
		TopLeftCell: "A2",
		ActivePane:  "bottomLeft",
	})

	for i, e := range entries {
		row := i + 2
		vals := []any{
			e.ID, e.FileName, e.FilePath, e.FileSize, e.SHA256,
			e.AddedAt, e.Status, e.UpdatedAt, e.Attempts, e.Note,
		}
		for ci, v := range vals {
			cell, _ := excelize.CoordinatesToCellName(ci+1, row)
			if err := f.SetCellValue(registrySheetName, cell, v); err != nil {
				return err
			}
			st := cellStyle
			if ci == 6 {
				switch e.Status {
				case StatusLoaded:
					st = loadedStyle
				case StatusProcessing:
					st = procStyle
				case StatusProcessed:
					st = doneStyle
				case StatusError:
					st = errStyle
				}
			}
			_ = f.SetCellStyle(registrySheetName, cell, cell, st)
		}
		_ = f.SetRowHeight(registrySheetName, row, 20)
	}

	widths := map[string]float64{
		"A": 8, "B": 28, "C": 52, "D": 15, "E": 18,
		"F": 20, "G": 16, "H": 20, "I": 10, "J": 46,
	}
	for col, w := range widths {
		_ = f.SetColWidth(registrySheetName, col, col, w)
	}

	tmpPath := filepath.Join(dir, fmt.Sprintf(".%s.%s.tmp.xlsx", filepath.Base(r.Path), randHex(6)))
	if err := f.SaveAs(tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("ocrqueue: сохранить временный файл реестра: %w", err)
	}

	var renameErr error
	for attempt := 0; attempt < 3; attempt++ {
		renameErr = os.Rename(tmpPath, r.Path)
		if renameErr == nil {
			return nil
		}
		time.Sleep(time.Duration(attempt+1) * 30 * time.Millisecond)
	}
	_ = os.Remove(tmpPath)
	return fmt.Errorf("ocrqueue: заменить главный Excel-файл %q: %w", r.Path, renameErr)
}

func inProcLockChan(key string) chan struct{} {
	inProcLocksMu.Lock()
	defer inProcLocksMu.Unlock()
	ch, ok := inProcLocks[key]
	if !ok {
		ch = make(chan struct{}, 1)
		inProcLocks[key] = ch
	}
	return ch
}

// withLock захватывает внутрипроцессный семафор и атомарную межпроцессную OS-блокировку <registry>.lock.
func (r *Registry) withLock(fn func() error) error {
	dir := filepath.Dir(r.Path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("ocrqueue: создать каталог для блокировки %q: %w", dir, err)
	}
	lockPath := r.Path + ".lock"
	timeout := r.LockTimeout
	if timeout <= 0 {
		timeout = defaultLockTimeout
	}
	deadline := time.Now().Add(timeout)

	ch := inProcLockChan(normalizePathKey(lockPath))
	rem := time.Until(deadline)
	if rem <= 0 {
		return ErrLockTimeout
	}
	timer := time.NewTimer(rem)
	select {
	case ch <- struct{}{}:
		timer.Stop()
	case <-timer.C:
		return ErrLockTimeout
	}
	defer func() { <-ch }()

	unlockOS, err := acquireOSFileLock(lockPath, deadline)
	if err != nil {
		return err
	}
	defer unlockOS()

	return fn()
}

func isValidStatus(status string) bool {
	return status == StatusLoaded || status == StatusProcessing || status == StatusProcessed || status == StatusError
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func normalizePathKey(p string) string {
	clean := filepath.Clean(p)
	return strings.ToLower(clean)
}

func appendNote(existing, extra string) string {
	existing = strings.TrimSpace(existing)
	extra = strings.TrimSpace(extra)
	if existing == "" {
		return extra
	}
	if extra == "" {
		return existing
	}
	return existing + "; " + extra
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
