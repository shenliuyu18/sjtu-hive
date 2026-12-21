//go:build !windows

package app

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var (
	fileKeyMu    sync.Mutex
	fileKeyValue []byte
)

func fileSecretKeyPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, AppName, "secret.key"), nil
}

func hasFileSecretKey() bool {
	path, err := fileSecretKeyPath()
	if err != nil {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && info.Size() == 32
}

// hasSealedSecretsNear reports whether encrypted credential files already
// exist. Generating a fresh master key while they do would silently orphan
// every stored credential, so callers must treat that as an error instead.
func hasSealedSecretsNear(keyPath string) bool {
	dirs := []string{
		filepath.Join(filepath.Dir(keyPath), "secrets"),
		filepath.Dir(keyPath),
	}
	if home, err := os.UserHomeDir(); err == nil {
		if platform, err := platformPaths(home); err == nil {
			dirs = append(dirs, filepath.Join(platform.Data, "secrets"))
		}
	}
	seen := map[string]bool{}
	for _, dir := range dirs {
		if seen[dir] {
			continue
		}
		seen[dir] = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".bin") {
				return true
			}
		}
	}
	return false
}

// loadOrCreateFileSecretKey reads the master key at path, creating it only
// when the file is genuinely absent and no sealed secrets depend on a
// previous key. Any other anomaly (unreadable file, wrong length, missing
// file with existing .bin credentials) is an error and the original file is
// left untouched.
func loadOrCreateFileSecretKey(path string, hasSealedSecrets func() bool) ([]byte, error) {
	base := filepath.Dir(path)
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		if len(data) != 32 {
			return nil, fmt.Errorf("主密钥文件长度无效（%d 字节），已保留原文件未覆盖", len(data))
		}
		return data, nil
	case !errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("读取主密钥失败，已保留原文件未覆盖：%w", err)
	}
	if hasSealedSecrets != nil && hasSealedSecrets() {
		return nil, errors.New("主密钥文件缺失但仍有加密凭据，已保留原数据未生成新密钥；请恢复 secret.key，或备份后清理旧凭据再重试")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		// Another process created it first; use theirs instead of clobbering.
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil, readErr
		}
		if len(data) != 32 {
			return nil, fmt.Errorf("主密钥文件长度无效（%d 字节），已保留原文件未覆盖", len(data))
		}
		return data, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := file.Write(key); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return nil, err
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	syncDirBestEffort(base)
	return key, nil
}

func syncDirBestEffort(dir string) {
	file, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = file.Sync()
	_ = file.Close()
}

// fileSecretKey is the fallback for non-Windows builds without a native
// credential store (and for darwin builds compiled with CGO disabled).
// Failures are not cached: a transient read error should not brick every
// credential operation until the app restarts.
func fileSecretKey() ([]byte, error) {
	fileKeyMu.Lock()
	defer fileKeyMu.Unlock()
	if len(fileKeyValue) == 32 {
		out := make([]byte, len(fileKeyValue))
		copy(out, fileKeyValue)
		return out, nil
	}
	path, err := fileSecretKeyPath()
	if err != nil {
		return nil, err
	}
	key, err := loadOrCreateFileSecretKey(path, func() bool {
		return hasSealedSecretsNear(path)
	})
	if err != nil {
		return nil, err
	}
	fileKeyValue = key
	out := make([]byte, len(key))
	copy(out, key)
	return out, nil
}
