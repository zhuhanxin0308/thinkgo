//go:build windows

// Package winfile 提供稳定文件锁、文件身份核验和原子替换。
package winfile

import (
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const shareMode = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

var ErrUnsafeFile = errors.New("文件身份不是安全的普通文件")

// nativePath 为超过 Win32 长度限制的普通路径选择扩展命名空间；短路径及显式设备路径保留原语义。
func nativePath(path string) (string, error) {
	if path == "" || len(path) < windows.MAX_PATH && filepath.IsAbs(path) || windowsNamespace(filepath.FromSlash(path)) {
		return path, nil
	}
	// 相对路径的限制包含当前目录。切换到扩展语法前，须先让 Win32 处理盘符、斜线和点分量。
	absolute, err := windows.FullPath(path)
	if err != nil {
		return "", err
	}
	if !exceedsWindowsPathLimit(absolute) {
		if exceedsWindowsPathLimit(path) {
			return absolute, nil
		}
		return path, nil
	}
	if windowsNamespace(absolute) {
		return absolute, nil
	}
	if strings.HasPrefix(absolute, `\\`) {
		return `\\?\UNC\` + absolute[2:], nil
	}
	return `\\?\` + absolute, nil
}

func windowsNamespace(path string) bool {
	return strings.HasPrefix(path, `\\?\`) || strings.HasPrefix(path, `\\.\`) || strings.HasPrefix(path, `\??\`)
}

func exceedsWindowsPathLimit(path string) bool {
	if len(path) < windows.MAX_PATH {
		return false
	}
	// MAX_PATH 以含终止符的 UTF-16 单元数计算，短中文路径仍交给普通 Win32 解析。
	units, err := windows.UTF16FromString(path)
	return err == nil && len(units) > windows.MAX_PATH
}

func nativePathPointer(path string) (*uint16, error) {
	name, err := nativePath(path)
	if err != nil {
		return nil, err
	}
	return windows.UTF16PtrFromString(name)
}

// Open 统一受管文件的共享模式和原生错误路径。
func Open(path string, access, disposition uint32) (*os.File, error) {
	return openFile(path, access, disposition, windows.FILE_ATTRIBUTE_NORMAL)
}

func openFile(path string, access, disposition, flags uint32) (*os.File, error) {
	name, err := nativePathPointer(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	handle, err := windows.CreateFile(name, access, shareMode, nil, disposition, flags, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(handle), path), nil
}

// LstatIdentity 从元数据句柄立即取得卷号和文件编号，保留末级重解析点自身的身份。
// Windows 的 os.Lstat 可能留待 SameFile 再按原路径打开文件，届时路径可能过长或已被替换。
func LstatIdentity(path string) (os.FileInfo, error) {
	file, err := openFile(path, 0, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	return info, errors.Join(err, file.Close())
}

// Matches 确认句柄、期望身份和当前路径指向同一普通文件；调用方继续使用该句柄执行操作。
func Matches(path string, handle *os.File, expected os.FileInfo) (os.FileInfo, bool, error) {
	opened, err := handle.Stat()
	if err != nil {
		return nil, false, err
	}
	if !opened.Mode().IsRegular() {
		return nil, false, ErrUnsafeFile
	}
	current, err := LstatIdentity(path)
	if errors.Is(err, os.ErrNotExist) {
		return opened, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if current.Mode()&os.ModeSymlink != 0 || !current.Mode().IsRegular() {
		return nil, false, ErrUnsafeFile
	}
	return opened, expected != nil && os.SameFile(expected, opened) && os.SameFile(opened, current), nil
}

// Delete 在核验过的句柄上设置删除标记，不重新按路径定位目标。
func Delete(handle *os.File) error {
	deleteEnabled := byte(1)
	err := windows.SetFileInformationByHandle(windows.Handle(handle.Fd()), windows.FileDispositionInfo, &deleteEnabled, uint32(unsafe.Sizeof(deleteEnabled)))
	runtime.KeepAlive(handle)
	return err
}

// RemoveIfSame 原子地绑定身份核验与删除对象，不删除已被替换的新文件。
func RemoveIfSame(path string, expected os.FileInfo) (removed bool, returnErr error) {
	handle, err := Open(path, windows.GENERIC_READ|windows.DELETE, windows.OPEN_EXISTING)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { returnErr = errors.Join(returnErr, handle.Close()) }()
	_, matches, err := Matches(path, handle, expected)
	if err != nil || !matches {
		return false, err
	}
	if err := Delete(handle); err != nil {
		return false, &os.PathError{Op: "remove", Path: path, Err: err}
	}
	return true, nil
}

// Replace 使用 POSIX 替换语义，允许共享删除读者继续读取旧文件。
// MoveFileEx 即使面对 FILE_SHARE_DELETE 句柄仍可能返回拒绝访问，不能靠重试保证正确性。
func Replace(source, target string) error {
	if err := replaceWithOpenReaders(source, target); err != nil {
		return &os.LinkError{Op: "rename", Old: source, New: target, Err: err}
	}
	return nil
}

func replaceWithOpenReaders(source, target string) (result error) {
	absolute, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	destination, err := nativePath(absolute)
	if err != nil {
		return err
	}
	name, err := windows.UTF16FromString(destination)
	if err != nil {
		return err
	}
	nameUnits := len(name)
	if nameUnits < 1 || nameUnits > windows.MAX_LONG_PATH {
		return windows.ERROR_FILENAME_EXCED_RANGE
	}
	handle, err := Open(source, windows.DELETE, windows.OPEN_EXISTING)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, handle.Close()) }()
	type renameInformation struct {
		flags      uint32
		_          windows.Handle
		nameLength uint32
		name       [1]uint16
	}
	var layout renameInformation
	nameBytes := (uint64(nameUnits) - 1) * 2
	// Win32 路径转换仍需要终止符；FileNameLength 不包含它，但缓冲区必须保留它。
	nameOffset := int(unsafe.Offsetof(layout.name))
	buffer := make([]byte, nameOffset+len(name)*2)
	bufferSize := uint64(len(buffer))
	if nameBytes > math.MaxUint32 || bufferSize > math.MaxUint32 {
		return windows.ERROR_FILENAME_EXCED_RANGE
	}
	// 使用 ABI 字段偏移编码字节，避免把变长缓冲区强转为越界结构体或切片。
	binary.LittleEndian.PutUint32(buffer[int(unsafe.Offsetof(layout.flags)):], windows.FILE_RENAME_REPLACE_IF_EXISTS|windows.FILE_RENAME_POSIX_SEMANTICS)
	binary.LittleEndian.PutUint32(buffer[int(unsafe.Offsetof(layout.nameLength)):], uint32(nameBytes))
	for index, unit := range name {
		binary.LittleEndian.PutUint16(buffer[nameOffset+index*2:], unit)
	}
	err = windows.SetFileInformationByHandle(windows.Handle(handle.Fd()), windows.FileRenameInfoEx, &buffer[0], uint32(bufferSize))
	runtime.KeepAlive(handle)
	// 仅不支持此信息类或语义的旧文件系统回退；权限和共享错误保留原始原因。
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) || errors.Is(err, windows.ERROR_INVALID_FUNCTION) {
		original, pathErr := nativePath(source)
		if pathErr != nil {
			return pathErr
		}
		return windows.Rename(original, destination)
	}
	return err
}
