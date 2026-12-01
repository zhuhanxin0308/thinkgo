//go:build !windows

package envkey

// Matches 按操作系统的规则比较环境变量名。
func Matches(key, normalized string) bool {
	return key == normalized
}
