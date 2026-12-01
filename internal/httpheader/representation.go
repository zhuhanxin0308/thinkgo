package httpheader

import (
	"net/http"
	"strings"
)

// RequiresOriginalRepresentation 检查依赖原实体字节的验证信息，供内容注入和压缩共用。
func RequiresOriginalRepresentation(headers http.Header) bool {
	for name, values := range headers {
		name = strings.TrimPrefix(name, http.TrailerPrefix)
		for _, value := range values {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			switch {
			case strings.EqualFold(name, "ETag"):
				if !strings.HasPrefix(value, "W/") {
					return true
				}
			case strings.EqualFold(name, "Content-Digest"), strings.EqualFold(name, "Repr-Digest"):
				return true
			case strings.EqualFold(name, "Trailer"):
				for field := range strings.SplitSeq(value, ",") {
					field = strings.TrimSpace(field)
					if strings.EqualFold(field, "Content-Digest") || strings.EqualFold(field, "Repr-Digest") || strings.EqualFold(field, "ETag") {
						return true
					}
				}
			}
		}
	}
	return false
}

// RemoveRepresentationValidators 清除被拒绝实体的标签与摘要，包括尚未发送的尾部字段。
func RemoveRepresentationValidators(headers http.Header) {
	for name := range headers {
		field := strings.TrimPrefix(name, http.TrailerPrefix)
		if strings.EqualFold(field, "ETag") || strings.EqualFold(field, "Content-Digest") || strings.EqualFold(field, "Repr-Digest") {
			delete(headers, name)
		}
	}
}
