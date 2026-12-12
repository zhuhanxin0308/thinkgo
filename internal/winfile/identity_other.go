//go:build !windows

package winfile

import "os"

// LstatIdentity 返回观察时的文件身份，不跟随末级符号链接。
func LstatIdentity(path string) (os.FileInfo, error) {
	return os.Lstat(path)
}
