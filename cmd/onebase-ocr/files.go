package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

func ensureWorkDirs(rc ResolvedConfig) error {
	if !rc.InputIsFile {
		if err := os.MkdirAll(rc.Config.Paths.InputDir, 0o750); err != nil {
			return fmt.Errorf("не удалось создать каталог input_dir %q: %w", rc.Config.Paths.InputDir, err)
		}
	}
	if err := os.MkdirAll(rc.Config.Paths.OutputDir, 0o750); err != nil {
		return fmt.Errorf("не удалось создать каталог output_dir %q: %w", rc.Config.Paths.OutputDir, err)
	}
	if rc.Config.Paths.ArchiveDir != "" {
		if err := os.MkdirAll(rc.Config.Paths.ArchiveDir, 0o750); err != nil {
			return fmt.Errorf("не удалось создать каталог archive_dir %q: %w", rc.Config.Paths.ArchiveDir, err)
		}
	}
	if rc.Config.Paths.ErrorDir != "" {
		if err := os.MkdirAll(rc.Config.Paths.ErrorDir, 0o750); err != nil {
			return fmt.Errorf("не удалось создать каталог error_dir %q: %w", rc.Config.Paths.ErrorDir, err)
		}
	}
	if rc.UseStateFile && rc.StateFile != "" {
		if err := os.MkdirAll(filepath.Dir(rc.StateFile), 0o750); err != nil {
			return fmt.Errorf("не удалось создать каталог файла состояния %q: %w", filepath.Dir(rc.StateFile), err)
		}
	}
	return nil
}

func sameDir(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	absA = filepath.Clean(absA)
	absB = filepath.Clean(absB)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(absA, absB)
	}
	return absA == absB
}

func isSubPath(path, dir string) bool {
	if dir == "" {
		return false
	}
	absPath, err1 := filepath.Abs(path)
	absDir, err2 := filepath.Abs(dir)
	if err1 != nil || err2 != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		absPath = strings.ToLower(absPath)
		absDir = strings.ToLower(absDir)
	}
	rel, err := filepath.Rel(absDir, absPath)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." && !filepath.IsAbs(rel))
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil || !errors.Is(err, os.ErrNotExist)
}

// reserveUniqueOutputPair выбирает свободные имена <stem>[_N].xlsx (и .json при
// необходимости) и атомарно резервирует их через O_EXCL, исключая гонки.
func reserveUniqueOutputPair(mu *sync.Mutex, dir, stem string, needJSON bool) (xlsxPath, jsonPath string, err error) {
	return reserveUniquePairWithExt(mu, dir, stem, ".xlsx", ".json", needJSON)
}

func reserveUniquePairWithExt(mu *sync.Mutex, dir, stem, primaryExt, jsonExt string, needJSON bool) (primaryPath, jsonPath string, err error) {
	mu.Lock()
	defer mu.Unlock()

	for i := 0; ; i++ {
		name := stem
		if i > 0 {
			name = fmt.Sprintf("%s_%d", stem, i)
		}
		xCand := filepath.Join(dir, name+primaryExt)
		jCand := filepath.Join(dir, name+jsonExt)

		if fileExists(xCand) || (needJSON && fileExists(jCand)) {
			continue
		}

		xf, err := os.OpenFile(xCand, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", "", fmt.Errorf("не удалось создать выходной файл %q: %w", xCand, err)
		}
		_ = xf.Close()

		if needJSON {
			jf, err := os.OpenFile(jCand, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				_ = os.Remove(xCand)
				if errors.Is(err, os.ErrExist) {
					continue
				}
				return "", "", fmt.Errorf("не удалось создать выходной файл %q: %w", jCand, err)
			}
			_ = jf.Close()
			return xCand, jCand, nil
		}
		return xCand, "", nil
	}
}

// reserveUniqueFile резервирует уникальное имя файла в каталоге dir (при коллизии
// добавляет суффикс _1, _2, ... перед расширением).
func reserveUniqueFile(mu *sync.Mutex, dir, baseName string) (string, error) {
	mu.Lock()
	defer mu.Unlock()

	ext := filepath.Ext(baseName)
	stem := strings.TrimSuffix(baseName, ext)

	for i := 0; ; i++ {
		name := baseName
		if i > 0 {
			name = fmt.Sprintf("%s_%d%s", stem, i, ext)
		}
		cand := filepath.Join(dir, name)
		if fileExists(cand) {
			continue
		}
		f, err := os.OpenFile(cand, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", fmt.Errorf("не удалось зарезервировать путь %q: %w", cand, err)
		}
		_ = f.Close()
		return cand, nil
	}
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// moveFileWithCollision переносит src в dstDir, не перезаписывая существующие файлы
// (при коллизии добавляет _1, _2, ...) и поддерживая перенос между разными дисками Windows.
func moveFileWithCollision(mu *sync.Mutex, src, dstDir string) (string, error) {
	dst, err := reserveUniqueFile(mu, dstDir, filepath.Base(src))
	if err != nil {
		return "", err
	}

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := os.Rename(src, dst); err == nil {
			return dst, nil
		} else {
			lastErr = err
		}
		time.Sleep(150 * time.Millisecond)
	}

	// Фолбэк для переноса между разными томами/дисками (например C:\ -> D:\).
	if err := copyFileToReserved(src, dst); err != nil {
		_ = os.Remove(dst)
		return "", fmt.Errorf("не удалось перенести %q в %q: %w (rename: %v)", src, dst, err, lastErr)
	}
	for attempt := 0; attempt < 3; attempt++ {
		if err := os.Remove(src); err == nil {
			return dst, nil
		} else {
			lastErr = err
		}
		time.Sleep(150 * time.Millisecond)
	}
	return dst, fmt.Errorf("файл скопирован в %q, но не удалось удалить исходник %q: %w", dst, src, lastErr)
}

func copyFileToReserved(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".move-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// isFileReady проверяет в режиме watch, что файл уже дописан на диск
// (ненулевой размер стабилен между проверками и файл открывается на чтение).
func isFileReady(ctx context.Context, path string, stabilityWait time.Duration) bool {
	info1, err := os.Stat(path)
	if err != nil || info1.IsDir() || info1.Size() == 0 {
		return false
	}

	f, err := os.Open(path)
	if err != nil {
		return false
	}
	_ = f.Close()

	if stabilityWait > 0 {
		timer := time.NewTimer(stabilityWait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}

	info2, err := os.Stat(path)
	if err != nil || info2.IsDir() {
		return false
	}
	return info1.Size() == info2.Size() && info1.ModTime().Equal(info2.ModTime())
}
