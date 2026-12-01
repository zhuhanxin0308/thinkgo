package exception

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	sourceWindowRadius = 8
	sourceNearRadius   = 2
	maxSourceLineBytes = 64 << 10
)

// parseGoStack 只解析堆栈元数据，不为 JSON 诊断读取源码文件。
func parseGoStack(stack string) []StackFrame {
	lines := strings.Split(stack, "\n")
	frames := make([]StackFrame, 0)

	for index := 0; index < len(lines); index++ {
		line := strings.TrimSpace(lines[index])
		if line == "" || strings.HasPrefix(line, "goroutine ") {
			continue
		}

		functionName := line
		// 参数位于行尾，接收者中的括号以及 created by 帧中的完整方法名属于符号。
		if left := strings.LastIndexByte(functionName, '('); left > 0 && strings.HasSuffix(functionName, ")") {
			functionName = functionName[:left]
		}

		if index+1 >= len(lines) {
			continue
		}

		file, lineNumber := parseFileLine(strings.TrimSpace(lines[index+1]))
		if file == "" {
			continue
		}

		frame := StackFrame{
			Function:  functionName,
			File:      file,
			ShortFile: filepath.Base(file),
			Line:      lineNumber,
		}
		frames = append(frames, frame)
		index++
	}

	return frames
}

// parseFileLine 解析堆栈中的文件位置信息。
func parseFileLine(value string) (string, int) {
	value = strings.TrimSpace(value)
	if index := strings.LastIndex(value, " +0x"); index > 0 {
		value = value[:index]
	}

	for index := len(value) - 1; index >= 0; index-- {
		if value[index] != ':' {
			continue
		}
		lineValue := value[index+1:]
		lineNumber, err := strconv.Atoi(lineValue)
		if err == nil {
			return value[:index], lineNumber
		}
	}

	return value, 0
}

// loadSourceContext 加载错误位置附近的源码上下文。
func loadSourceContext(filePath string, targetLine int, contextLines int) []SourceLine {
	// #nosec G304 -- filePath 来自运行时 Go 堆栈，调试源码读取仅在受控调试边界内执行。
	file, err := os.Open(filePath)
	if err != nil {
		return nil
	}
	defer file.Close()

	startLine := targetLine - contextLines
	if startLine < 1 {
		startLine = 1
	}
	endLine := targetLine + contextLines

	lines := make([]SourceLine, 0, endLine-startLine+1)
	reader := bufio.NewReader(file)
	for lineNumber := 1; lineNumber <= endLine; lineNumber++ {
		content, err := readSourceLine(reader, lineNumber >= startLine)
		if err != nil {
			break
		}
		if lineNumber < startLine {
			continue
		}

		lines = append(lines, SourceLine{
			Number:    lineNumber,
			Content:   content,
			IsCurrent: lineNumber == targetLine,
			IsNear:    lineNumber >= targetLine-sourceNearRadius && lineNumber <= targetLine+sourceNearRadius,
		})
	}

	return lines
}

// readSourceLine 分段消费整行，窗口外不复制，窗口内只保留有界的可展示前缀。
func readSourceLine(reader *bufio.Reader, display bool) (string, error) {
	var content strings.Builder
	var continued, truncated bool
	for {
		part, err := reader.ReadSlice('\n')
		if err != nil && err != bufio.ErrBufferFull && err != io.EOF {
			return "", err
		}
		if err == io.EOF && len(part) == 0 && !continued {
			return "", io.EOF
		}
		if display {
			if err == nil {
				part = part[:len(part)-1]
			}
			// 为可能横跨缓冲边界的 CRLF 多留一个字节，刚好达到上限的行仍完整展示。
			n := min(len(part), maxSourceLineBytes+1-content.Len())
			content.Write(part[:n])
			truncated = truncated || n < len(part)
		}
		if err != bufio.ErrBufferFull {
			break
		}
		continued = true
	}
	line := strings.TrimSuffix(content.String(), "\r")
	if truncated || len(line) > maxSourceLineBytes {
		// 可能在 UTF-8 字符中间截断，只显示完整的源码字符。
		return strings.ToValidUTF8(line[:maxSourceLineBytes], "") + "…", nil
	}
	return line, nil
}

// isRuntimeFrame 判断该帧是否属于运行时或框架内部噪声。
func isRuntimeFrame(functionName string) bool {
	return strings.HasPrefix(functionName, "runtime.") ||
		strings.HasPrefix(functionName, "runtime/debug.") ||
		strings.Contains(functionName, "exception.") ||
		strings.Contains(functionName, "middleware.")
}
