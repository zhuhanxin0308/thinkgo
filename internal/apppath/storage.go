package apppath

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

var errInvalidApplicationStoragePath = errors.New("应用存储路径非法")

// Storage 将相对路径限制在当前应用的运行目录，保留显式指定的绝对路径。
func Storage(runtimePath, configuredPath string) (string, error) {
	if configuredPath == "" || strings.TrimSpace(configuredPath) != configuredPath ||
		!utf8.ValidString(configuredPath) || ContainsControl(configuredPath) {
		return "", fmt.Errorf("%w: 路径必须是不含首尾空白和控制字符的有效字符串", errInvalidApplicationStoragePath)
	}
	if filepath.IsAbs(configuredPath) || filepath.VolumeName(configuredPath) != "" {
		return resolveStorage(runtimePath, configuredPath)
	}
	for _, segment := range strings.FieldsFunc(configuredPath, func(r rune) bool {
		return r == '/' || r == '\\'
	}) {
		if segment == ".." {
			return "", fmt.Errorf("%w: 相对路径不能包含父级目录", errInvalidApplicationStoragePath)
		}
	}

	cleaned := filepath.Clean(filepath.FromSlash(configuredPath))
	cleanedSlash := filepath.ToSlash(cleaned)
	if cleanedSlash == "runtime" {
		return runtimePath, nil
	}
	cleanedSlash = strings.TrimPrefix(cleanedSlash, "runtime/")
	if cleanedSlash == "" || cleanedSlash == "." {
		return runtimePath, nil
	}
	// 去掉 runtime 前缀后，首段可能露出原本位于路径中间的空白。
	if strings.TrimSpace(cleanedSlash) != cleanedSlash {
		return "", errors.New("path 必须是不含首尾空白和控制字符的有效字符串")
	}
	return resolveStorage(runtimePath, cleanedSlash)
}

func resolveStorage(basePath, configuredPath string) (string, error) {
	cleaned := filepath.Clean(configuredPath)
	if filepath.IsAbs(cleaned) {
		return cleaned, nil
	}
	root, err := filepath.Abs(basePath)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.Abs(filepath.Join(root, cleaned))
	if err != nil {
		return "", err
	}
	relative, err := filepath.Rel(root, resolved)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", errors.New("相对路径不能离开应用根目录")
	}
	return filepath.Clean(resolved), nil
}

// ContainsControl 判断路径和缓存前缀是否包含控制字符。
func ContainsControl(value string) bool {
	for _, character := range value {
		if unicode.IsControl(character) {
			return true
		}
	}
	return false
}
