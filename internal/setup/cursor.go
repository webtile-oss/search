package setup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/webtile-oss/search/internal/brand"
)

const (
	cursorBackupLayout = "20060102T150405.000000000Z"
	maxCursorMCPBytes  = 4 << 20
	cursorFileMode     = fs.FileMode(0o600)
)

var cursorUTF8BOM = []byte("\xef\xbb\xbf")

type cursorMCPFile struct {
	path   string
	raw    []byte
	exists bool
	doc    map[string]any
}

// checkCursorTarget verifies that neither dir nor path is a symlink or non-regular target.
func checkCursorTarget(dir, path string) error {
	if dInfo, err := os.Lstat(dir); err == nil {
		if dInfo.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink directory %s; setup changed nothing", dir)
		}
		if !dInfo.IsDir() {
			return fmt.Errorf("%s is not a directory; setup changed nothing", dir)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink target %s; setup changed nothing", path)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file; setup changed nothing", path)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// loadCursorMCP reads path, refusing symlink targets or non-regular files.
func loadCursorMCP(path string) (cursorMCPFile, error) {
	dir := filepath.Dir(path)
	if err := checkCursorTarget(dir, path); err != nil {
		return cursorMCPFile{}, err
	}

	file := cursorMCPFile{path: path}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		file.doc = map[string]any{}
		return file, nil
	}
	if err != nil {
		return cursorMCPFile{}, err
	}
	if !info.Mode().IsRegular() {
		return cursorMCPFile{}, fmt.Errorf("%s is not a regular file", path)
	}

	fh, err := os.Open(path) //nolint:gosec // Validated user Cursor config path.
	if err != nil {
		return cursorMCPFile{}, err
	}
	defer func() { _ = fh.Close() }()

	raw, err := io.ReadAll(io.LimitReader(fh, maxCursorMCPBytes+1))
	if err != nil {
		return cursorMCPFile{}, err
	}
	if len(raw) > maxCursorMCPBytes {
		return cursorMCPFile{}, fmt.Errorf("%s exceeds %d bytes; setup changed nothing", path, maxCursorMCPBytes)
	}
	doc, err := decodeCursorMCP(raw)
	if err != nil {
		return cursorMCPFile{}, fmt.Errorf("%s is not a JSON object (%w); fix or remove it, setup changed nothing", path, err)
	}
	file.raw = raw
	file.exists = true
	file.doc = doc
	return file, nil
}

func decodeCursorMCP(raw []byte) (map[string]any, error) {
	data := bytes.TrimPrefix(raw, cursorUTF8BOM)
	if len(bytes.TrimSpace(data)) == 0 {
		return map[string]any{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("data follows the JSON object")
	}
	if doc == nil {
		return nil, errors.New("the value is null")
	}
	return doc, nil
}

func encodeCursorMCP(doc map[string]any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (f cursorMCPFile) servers() (map[string]any, error) {
	raw, ok := f.doc["mcpServers"]
	if !ok {
		return map[string]any{}, nil
	}
	servers, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s: mcpServers is not a JSON object; setup changed nothing", f.path)
	}
	return servers, nil
}

func (f cursorMCPFile) registered() (bool, error) {
	servers, err := f.servers()
	if err != nil {
		return false, err
	}
	_, ok := servers[setupServerName]
	return ok, nil
}

func (f cursorMCPFile) withServer(entry map[string]any) (cursorMCPFile, error) {
	servers, err := f.servers()
	if err != nil {
		return cursorMCPFile{}, err
	}
	if entry == nil {
		delete(servers, setupServerName)
	} else {
		servers[setupServerName] = entry
	}
	f.doc["mcpServers"] = servers
	return f, nil
}

func (f cursorMCPFile) save(now time.Time) (string, error) {
	dir := filepath.Dir(f.path)
	if err := checkCursorTarget(dir, f.path); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	data, err := encodeCursorMCP(f.doc)
	if err != nil {
		return "", err
	}
	backup := ""
	if f.exists {
		baseBackup := cursorBackupPath(f.path, now)
		var bErr error
		backup, bErr = writeUniqueBackupFile(baseBackup, f.raw)
		if bErr != nil {
			return "", fmt.Errorf("backup %s: %w", backup, bErr)
		}
	}
	if err := replaceFileAtomic(f.path, data, cursorFileMode); err != nil {
		return backup, err
	}
	return backup, nil
}

func cursorBackupPath(path string, now time.Time) string {
	return path + "." + brand.BinaryName + "-backup-" + now.UTC().Format(cursorBackupLayout)
}

func writeUniqueBackupFile(basePath string, data []byte) (string, error) {
	if err := writeBackupFile(basePath, data); err == nil || !errors.Is(err, fs.ErrExist) {
		return basePath, err
	}
	for i := 1; i <= 1000; i++ {
		candidate := fmt.Sprintf("%s-%d", basePath, i)
		err := writeBackupFile(candidate, data)
		if err == nil || !errors.Is(err, fs.ErrExist) {
			return candidate, err
		}
	}
	return basePath, fmt.Errorf("exhausted backup filenames beside %s", basePath)
}

func cursorEntry(command string) map[string]any {
	return map[string]any{"command": command, "args": []any{setupMCPArg}}
}

func writeBackupFile(path string, data []byte) error {
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("refusing symlink backup path %s", path)
		}
	}
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, cursorFileMode) //nolint:gosec // Exclusive 0600 backup beside Cursor config.
	if err != nil {
		return err
	}
	_, err = fh.Write(data)
	if closeErr := fh.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

func replaceFileAtomic(path string, data []byte, perm fs.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"."+brand.BinaryName+"-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(perm)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpName, path)
	}
	if err != nil {
		_ = os.Remove(tmpName)
	}
	return err
}
