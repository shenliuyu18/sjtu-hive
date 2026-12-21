//go:build !windows && !darwin

package app

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
)

func edgeLogin(context.Context, *slog.Logger, func(string)) ([]cookieRecord, error) {
	return nil, errors.New("当前平台不支持 Edge 登录")
}

func edgeProfileDir() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, AppName, "browser-login"), nil
}
