package httpheader

import (
	"net/http"
	"strings"
)

// RequiresOriginalRepresentation 检查依赖原实体字节的验证信息，供内容注入和压缩共用。
func RequiresOriginalRepresentation(headers http.Header) bool {
	return representationNeedsIdentity(headers, true)
}

// HasDigest 检查已提供的内容或表示摘要，包含已预告的尾字段。
func HasDigest(headers http.Header) bool {
	return representationNeedsIdentity(headers, false)
}

func representationNeedsIdentity(headers http.Header, includeEntityTag bool) bool {
	for name, values := range headers {
		name, trailer := strings.CutPrefix(name, http.TrailerPrefix)
		if trailer && isDigestField(name) {
			// 即使值尚未生成，net/http 也把带此前缀的键视为尾字段。
			return true
		}
		for _, value := range values {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			switch {
			case includeEntityTag && strings.EqualFold(name, "ETag"):
				if !strings.HasPrefix(value, "W/") {
					return true
				}
			case isDigestField(name):
				return true
			case strings.EqualFold(name, "Trailer"):
				for field := range strings.SplitSeq(value, ",") {
					field = strings.TrimSpace(field)
					if isDigestField(field) || includeEntityTag && strings.EqualFold(field, "ETag") {
						return true
					}
				}
			}
		}
	}
	return false
}

func isDigestField(name string) bool {
	return strings.EqualFold(name, "Content-Digest") || strings.EqualFold(name, "Repr-Digest")
}

// RemoveRepresentationValidators 清除被拒绝实体的标签与摘要，包括尚未发送的尾部字段。
func RemoveRepresentationValidators(headers http.Header) {
	for name := range headers {
		field := strings.TrimPrefix(name, http.TrailerPrefix)
		if strings.EqualFold(field, "ETag") || isDigestField(field) {
			delete(headers, name)
		}
	}
}
