package main

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/zhuhanxin0308/thinkgo/v3/internal/regularfile"
	"github.com/zhuhanxin0308/thinkgo/v3/internal/winfile"
)

const (
	// 此 SHA-256 对应框架根目录 LICENSE 的完整 LF 原文，Windows 检出时只还原 CRLF。
	frameworkLicenseSHA256 = "c71d239df91726fc519c6eb72d318ec65820627232b2f796219e87dcf35d0ab4"
	// 足以容纳完整框架许可证的 LF、CRLF 版本及单行 SPDX 声明，超过上限不截取推断。
	maxLicenseEvidenceBytes = 16 << 10
)

// 完整许可 ID 来自 SPDX license-list-data v3.21 的 json/licenses.json（Git blob 8e76cd6c2b608a6c9a64803c663449c8fa49d255）。
// 全部属于 CycloneDX specification 1.5 的 schema/spdx.schema.json（Git blob f04d013c74c48de35726e93e367f0f738f51135d），不含独立例外 ID。
//
//go:embed spdx-license-ids.txt
var spdxLicenseIDs string

// 只采信 go list 选中的主模块根目录。缺少可核验证据时，清单保留组件并省略许可证。
func rootModuleLicenses(module moduleInfo) []licenseChoice {
	if module.Dir == "" {
		return nil
	}
	path := filepath.Join(module.Dir, "LICENSE")
	candidate, err := winfile.LstatIdentity(path)
	if err != nil || !candidate.Mode().IsRegular() || candidate.Size() > maxLicenseEvidenceBytes {
		return nil
	}
	file, opened, err := regularfile.Open(path)
	if err != nil {
		return nil
	}
	defer file.Close()
	if !os.SameFile(candidate, opened) {
		return nil
	}
	content, err := io.ReadAll(io.LimitReader(file, maxLicenseEvidenceBytes+1))
	if err != nil || len(content) > maxLicenseEvidenceBytes {
		return nil
	}
	// 整份文件必须只有一条 SPDX 声明。正文提及、复合表达式和相互矛盾的多条声明均不能证明单一许可。
	if declaration, ok := strings.CutPrefix(strings.TrimSpace(string(content)), "SPDX-License-Identifier:"); ok {
		id := strings.Trim(declaration, " \t")
		for known := range strings.FieldsSeq(spdxLicenseIDs) {
			if known == id {
				return []licenseChoice{{License: license{ID: id}}}
			}
		}
	}
	if module.Path == defaultModuleName {
		digest := sha256.Sum256(bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n")))
		if hex.EncodeToString(digest[:]) == frameworkLicenseSHA256 {
			return []licenseChoice{{License: license{ID: "Apache-2.0"}}}
		}
	}
	return nil
}
